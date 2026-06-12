package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	copilot "github.com/github/copilot-sdk/go"

	wrapper "github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/metrics"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/oai"
)

const maxRequestBodySize = 50 * 1024 * 1024 // 50 MB

// ChatCompletions returns the handler for POST /v1/chat/completions.
func ChatCompletions(client *wrapper.Client, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			oai.WriteError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
			return
		}

		var req oai.ChatCompletionRequest
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			oai.WriteError(w, http.StatusBadRequest, "invalid request body: "+err.Error(), "invalid_request_error")
			return
		}

		if req.Model == "" {
			oai.WriteError(w, http.StatusBadRequest, "model is required", "invalid_request_error")
			return
		}
		if len(req.Messages) == 0 {
			oai.WriteError(w, http.StatusBadRequest, "messages is required", "invalid_request_error")
			return
		}

		// Enrich logger with client identity for debugging disconnects
		reqLogger := logger.With(
			"remote_addr", r.RemoteAddr,
			"user_agent", r.UserAgent(),
		)

		if req.Stream {
			handleStreaming(r.Context(), w, client, &req, reqLogger)
		} else {
			handleNonStreaming(r.Context(), w, client, &req, reqLogger)
		}
	}
}

// truncate returns the first n runes of s, appending "…" if truncated.
func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

// buildPrompt concatenates user/assistant messages into a single prompt for the SDK.
// The last user message becomes the prompt; prior messages provide conversation context.
func buildPrompt(messages []oai.Message) string {
	if len(messages) == 0 {
		return ""
	}

	// If there's only one non-system message, use it directly.
	var nonSystem []oai.Message
	for _, m := range messages {
		if m.Role != "system" {
			nonSystem = append(nonSystem, m)
		}
	}

	if len(nonSystem) == 1 {
		return nonSystem[0].Content.TextContent()
	}

	// For multi-turn, format as a conversation prompt.
	var sb strings.Builder
	for _, m := range nonSystem {
		sb.WriteString(fmt.Sprintf("[%s]: %s\n\n", m.Role, m.Content.TextContent()))
	}
	return sb.String()
}

// extractSystemMessage returns the combined system messages.
func extractSystemMessage(messages []oai.Message) string {
	var parts []string
	for _, m := range messages {
		if m.Role == "system" {
			parts = append(parts, m.Content.TextContent())
		}
	}
	return strings.Join(parts, "\n")
}

func handleNonStreaming(ctx context.Context, w http.ResponseWriter, client *wrapper.Client, req *oai.ChatCompletionRequest, logger *slog.Logger) {
	start := time.Now()
	logger.Info("chat completion request",
		"model", req.Model,
		"stream", false,
		"messages", len(req.Messages),
		"preview", truncate(req.Messages[len(req.Messages)-1].Content.TextContent(), 80),
	)

	attachments, err := extractAttachments(req.Messages, logger)
	if err != nil {
		logger.Error("failed to extract attachments", "error", err)
		metrics.RecordCompletion(req.Model, false, "error", time.Since(start))
		oai.WriteError(w, http.StatusBadRequest, "failed to process attachments: "+err.Error(), "invalid_request_error")
		return
	}
	metrics.RecordImageAttachments(len(attachments))

	session, err := createSession(ctx, client, req, false)
	if err != nil {
		logger.Error("failed to create session", "error", err)
		metrics.RecordCompletion(req.Model, false, "error", time.Since(start))
		oai.WriteError(w, http.StatusInternalServerError, "failed to create session", "server_error")
		return
	}
	defer session.Disconnect()

	sendCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	reply, err := session.SendAndWait(sendCtx, copilot.MessageOptions{
		Prompt:      buildPrompt(req.Messages),
		Attachments: attachments,
	})
	if err != nil {
		logger.Error("failed to send message", "error", err)
		metrics.RecordCompletion(req.Model, false, "error", time.Since(start))
		oai.WriteError(w, http.StatusInternalServerError, "failed to get completion", "server_error")
		return
	}

	content := ""
	if reply != nil {
		if d, ok := reply.Data.(*copilot.AssistantMessageData); ok {
			content = d.Content
		}
	}

	completionID := oai.NewCompletionID()
	resp := oai.ChatCompletionResponse{
		ID:      completionID,
		Object:  "chat.completion",
		Created: oai.NowUnix(),
		Model:   req.Model,
		Choices: []oai.Choice{
			{
				Index: 0,
				Message: &oai.Message{
					Role:    "assistant",
					Content: oai.NewTextContent(content),
				},
				FinishReason: oai.StringPtr("stop"),
			},
		},
	}

	metrics.RecordCompletion(req.Model, false, "success", time.Since(start))
	oai.WriteJSON(w, http.StatusOK, resp)
}

func handleStreaming(ctx context.Context, w http.ResponseWriter, client *wrapper.Client, req *oai.ChatCompletionRequest, logger *slog.Logger) {
	start := time.Now()
	logger.Info("chat completion request",
		"model", req.Model,
		"stream", true,
		"messages", len(req.Messages),
		"preview", truncate(req.Messages[len(req.Messages)-1].Content.TextContent(), 80),
	)

	attachments, err := extractAttachments(req.Messages, logger)
	if err != nil {
		logger.Error("failed to extract attachments", "error", err)
		metrics.RecordCompletion(req.Model, true, "error", time.Since(start))
		oai.WriteError(w, http.StatusBadRequest, "failed to process attachments: "+err.Error(), "invalid_request_error")
		return
	}
	metrics.RecordImageAttachments(len(attachments))

	sse, err := oai.NewSSEWriter(w)
	if err != nil {
		metrics.RecordCompletion(req.Model, true, "error", time.Since(start))
		oai.WriteError(w, http.StatusInternalServerError, "streaming not supported", "server_error")
		return
	}

	session, err := createSession(ctx, client, req, true)
	if err != nil {
		logger.Error("failed to create session", "error", err)
		metrics.RecordCompletion(req.Model, true, "error", time.Since(start))
		_ = sse.WriteEvent(oai.ErrorResponse{
			Error: oai.ErrorDetail{Message: "failed to create session", Type: "server_error"},
		})
		_ = sse.WriteDone()
		return
	}
	defer session.Disconnect()

	completionID := oai.NewCompletionID()
	created := oai.NowUnix()

	done := make(chan struct{})
	// continueCh signals the wait loop to send one auto-continue follow-up when
	// the main agent ends its turn after using sub-agents without synthesizing.
	continueCh := make(chan struct{}, 1)
	var once sync.Once
	var gotDelta atomic.Bool
	var writeErrors atomic.Int64
	// lastWriteNano tracks the last time anything was written to the SSE stream,
	// so the heartbeat only pings during genuinely idle gaps.
	var lastWriteNano atomic.Int64
	lastWriteNano.Store(time.Now().UnixNano())
	// lastActivityNano tracks the last time ANY SDK event arrived (delta, tool
	// progress, sub-agent event, reasoning, etc.). The wait loop uses it as an
	// inactivity watchdog so a long-but-active task is never killed, while a
	// genuinely stalled one still terminates. Distinct from lastWriteNano so
	// heartbeat writes cannot reset it.
	var lastActivityNano atomic.Int64
	lastActivityNano.Store(time.Now().UnixNano())

	// Send the initial chunk with role
	if err := sse.WriteEvent(oai.ChatCompletionChunk{
		ID:      completionID,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   req.Model,
		Choices: []oai.Choice{
			{
				Index: 0,
				Delta: &oai.DeltaMessage{Role: "assistant"},
			},
		},
	}); err != nil {
		writeErrors.Add(1)
		logger.Debug("SSE write error (initial chunk)", "error", err)
	}

	emit := func(text string) {
		if text == "" {
			return
		}
		if err := sse.WriteEvent(oai.ChatCompletionChunk{
			ID:      completionID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   req.Model,
			Choices: []oai.Choice{
				{
					Index: 0,
					Delta: &oai.DeltaMessage{Content: &text},
				},
			},
		}); err != nil {
			writeErrors.Add(1)
			logger.Debug("SSE write error", "error", err)
		}
		lastWriteNano.Store(time.Now().UnixNano())
	}

	// Per-agent buffering: the main agent streams live; each sub-agent's tokens
	// accumulate in its own buffer (keyed by agentId) and flush as a single
	// ordered block when the main agent resumes or the session goes idle. This
	// shows each sub-agent's direction grouped together instead of interleaving
	// parallel sub-agents token-by-token.
	var mu sync.Mutex
	finished := false // guarded by mu; set true once [DONE] has been written
	// Auto-continue (guarded by mu): if the main agent launches sub-agents and
	// then ends its turn without synthesizing, the wait loop sends ONE follow-up
	// asking it to synthesize. continues caps retries to avoid loops/quota blowup.
	const maxContinues = 1
	continues := 0
	sawSubStarted := false
	mainCharsSinceSub := 0 // main-agent chars emitted since the last sub-agent activity
	// mainLiveLen tracks how many bytes of the CURRENT main-agent message have
	// already been streamed live via deltas. On that message's final
	// AssistantMessageData we emit only the un-streamed tail (len(final) >
	// mainLiveLen), then reset to 0 for the next message. This guarantees the
	// main agent's post-tool final answer is never dropped when it arrives as a
	// non-streamed final (deltas were already seen earlier in the turn), while
	// never duplicating text that did stream. Guarded by mu.
	mainLiveLen := 0
	// subBuffers holds each sub-agent's COMMITTED transcript: the concatenation of
	// its completed messages. The Copilot SDK always sends a final
	// assistant.message (AssistantMessageData) per message with the full content —
	// even in streaming mode and even after tool calls — so committing those finals
	// captures the entire sub-agent transcript (intro + post-tool findings), in
	// order, with no duplication of the streamed deltas.
	subBuffers := map[string]*strings.Builder{}
	// subLiveMsg holds the in-flight deltas for a sub-agent's CURRENT message only.
	// It is a fallback: if a final message never arrives (it normally always does),
	// the accumulated deltas are emitted at flush time instead.
	subLiveMsg := map[string]*strings.Builder{}
	var subOrder []string     // agentIds in first-seen order
	var startedNames []string // display names from subagent.started, in order

	bufFor := func(agentID string) *strings.Builder {
		b, ok := subBuffers[agentID]
		if !ok {
			b = &strings.Builder{}
			subBuffers[agentID] = b
			subOrder = append(subOrder, agentID)
		}
		return b
	}
	liveMsg := func(agentID string) *strings.Builder {
		b, ok := subLiveMsg[agentID]
		if !ok {
			b = &strings.Builder{}
			subLiveMsg[agentID] = b
		}
		return b
	}
	// subFlushed tracks which sub-agents have already had their dropdown emitted,
	// so each appears exactly once (never partially). Guarded by mu.
	subFlushed := map[string]bool{}

	// emitAgentDropdown emits one sub-agent's full transcript as a collapsible
	// <details> block (Open WebUI renders these as dropdowns the user can expand).
	// Emitted once — when the sub-agent completes or at session idle — never
	// partially (an open <details> does not render until </details> arrives, so
	// partial flushes would fragment the output). Caller must hold mu. The newline
	// right after <details> and the <summary> line are required by Open WebUI's
	// markdown parser.
	emitAgentDropdown := func(i int, id string) {
		if subFlushed[id] {
			return
		}
		content := ""
		if b := subBuffers[id]; b != nil {
			content = strings.TrimSpace(b.String())
		}
		if content == "" {
			// Fallback: no committed final message yet; use any in-flight deltas
			// so we never show an empty dropdown.
			if lm := subLiveMsg[id]; lm != nil {
				content = strings.TrimSpace(lm.String())
			}
		}
		if content == "" {
			return
		}
		label := fmt.Sprintf("Sub-agent #%d", i+1)
		if i < len(startedNames) && startedNames[i] != "" {
			label = fmt.Sprintf("%s #%d", startedNames[i], i+1)
		}
		emit(fmt.Sprintf("\n\n<details>\n<summary>%s — findings (click to expand)</summary>\n\n%s\n\n</details>\n\n", label, content))
		subFlushed[id] = true
	}
	// flushSubBuffers emits dropdowns for every not-yet-emitted sub-agent.
	// Caller must hold mu.
	flushSubBuffers := func() {
		for i, id := range subOrder {
			emitAgentDropdown(i, id)
		}
	}
	// flushAgent emits the dropdown for one sub-agent (by agentId) once it has
	// completed. Caller must hold mu.
	flushAgent := func(id string) {
		for i, oid := range subOrder {
			if oid == id {
				emitAgentDropdown(i, id)
				return
			}
		}
	}

	unsubscribe := session.On(func(event copilot.SessionEvent) {
		mu.Lock()
		defer mu.Unlock()

		// Any event = activity; reset the inactivity watchdog.
		lastActivityNano.Store(time.Now().UnixNano())

		agentID := ""
		if event.AgentID != nil {
			agentID = *event.AgentID
		}
		isSubAgent := agentID != ""

		switch d := event.Data.(type) {
		case *copilot.AssistantMessageDeltaData:
			if isSubAgent {
				// Accumulate the sub-agent's in-flight message deltas in a temp buffer.
				// We don't stream them live (parallel sub-agents would interleave) and
				// the authoritative copy is the final AssistantMessageData committed
				// below; this temp is only a fallback if that final never arrives.
				bufFor(agentID) // register first-seen ordering
				liveMsg(agentID).WriteString(d.DeltaContent)
				mainCharsSinceSub = 0
				return
			}
			// Main agent producing output: stream it live. Do NOT flush sub-agent
			// buffers here — they are emitted as complete dropdowns on completion or
			// at idle, so the main agent's text never fragments them.
			gotDelta.Store(true)
			mainCharsSinceSub += len(d.DeltaContent)
			mainLiveLen += len(d.DeltaContent)
			emit(d.DeltaContent)

		case *copilot.SubagentStartedData:
			sawSubStarted = true
			mainCharsSinceSub = 0
			idx := len(startedNames) + 1
			startedNames = append(startedNames, d.AgentDisplayName)
			desc := ""
			if d.AgentDescription != "" {
				desc = " — " + d.AgentDescription
			}
			emit(fmt.Sprintf("\n\n---\n**Sub-agent #%d started: %s**%s\n\n", idx, d.AgentDisplayName, desc))

		case *copilot.SubagentCompletedData:
			// Sub-agent finished: its buffer is final, so emit its dropdown now
			// (best-effort by agentId; idle flush is the catch-all if this event
			// carries no/!matching agentId).
			mainCharsSinceSub = 0
			if agentID != "" {
				flushAgent(agentID)
			}

		case *copilot.SubagentFailedData:
			mainCharsSinceSub = 0
			emit(fmt.Sprintf("\n\n**Sub-agent failed: %s** — %s\n\n---\n\n", d.AgentDisplayName, d.Error))

		case *copilot.AssistantMessageData:
			if isSubAgent {
				// A sub-agent message is complete. The final event always carries the
				// full content of THIS message (even when streaming, and including the
				// post-tool findings that arrive as a final with no deltas), so commit
				// it to the transcript and reset the in-flight temp. Multiple messages
				// per sub-agent (intro before tools, then findings after) concatenate
				// in order so the dropdown shows everything, not just the first line.
				if d.Content != "" {
					b := bufFor(agentID)
					if b.Len() > 0 {
						b.WriteString("\n\n")
					}
					b.WriteString(d.Content)
				}
				if lm := subLiveMsg[agentID]; lm != nil {
					lm.Reset()
				}
				mainCharsSinceSub = 0
				return
			}
			// Main-agent message complete. Emit only the portion not already
			// streamed via deltas: for a fully-streamed message the tail is empty
			// (no duplication); for a non-streamed final — e.g. the answer the model
			// produces after a tool-use turn, which can arrive with no preceding
			// deltas — the whole content is emitted instead of being dropped
			// (previously gated behind a session-global "never streamed" flag, which
			// silently swallowed post-tool answers). Flush any not-yet-shown
			// sub-agent dropdowns first so they precede the synthesized answer, then
			// reset the per-message counter for the next message.
			flushSubBuffers()
			if len(d.Content) > mainLiveLen {
				tail := d.Content[mainLiveLen:]
				mainCharsSinceSub += len(tail)
				emit(tail)
			}
			mainLiveLen = 0

		case *copilot.SessionIdleData:
			// Flush any sub-agent output not yet picked up by a main-agent resume
			// (e.g. the turn ended right after the sub-agents produced results).
			flushSubBuffers()
			// Auto-continue: if sub-agents ran but the main agent produced almost
			// no text of its own afterward, it dispatched background work and ended
			// the turn without synthesizing. Nudge it once (same session keeps the
			// sub-agent results in context) instead of finishing with no answer.
			if sawSubStarted && mainCharsSinceSub < 300 && continues < maxContinues {
				continues++
				logger.Info("auto-continue: sub-agents ran without main-agent synthesis; nudging",
					"continues", continues, "main_chars_since_sub", mainCharsSinceSub)
				emit("\n\n_Synthesizing results…_\n\n")
				select {
				case continueCh <- struct{}{}:
				default:
				}
				return
			}
			metrics.RecordCompletion(req.Model, true, "success", time.Since(start))
			// Send the final chunk with finish_reason
			_ = sse.WriteEvent(oai.ChatCompletionChunk{
				ID:      completionID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   req.Model,
				Choices: []oai.Choice{
					{
						Index:        0,
						Delta:        &oai.DeltaMessage{},
						FinishReason: oai.StringPtr("stop"),
					},
				},
			})
			_ = sse.WriteDone()
			finished = true
			once.Do(func() { close(done) })
		}
	})
	defer unsubscribe()

	// Heartbeat: keep the SSE connection warm during quiet periods (e.g. while
	// the main agent waits for background sub-agents whose tokens are buffered
	// rather than streamed live). Without it, a long no-data gap trips idle/read
	// timeouts on the ingress or the Open WebUI HTTP client, surfacing as
	// "TransferEncodingError: Not enough data to satisfy transfer length header".
	// SSE comment lines are ignored by clients (same pattern OpenRouter uses).
	hbStop := make(chan struct{})
	defer close(hbStop)
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-hbStop:
				return
			case <-t.C:
				mu.Lock()
				if finished {
					mu.Unlock()
					return
				}
				if time.Since(time.Unix(0, lastWriteNano.Load())) >= 10*time.Second {
					if err := sse.WriteComment("keepalive"); err != nil {
						writeErrors.Add(1)
						logger.Debug("SSE heartbeat error", "error", err)
					} else {
						lastWriteNano.Store(time.Now().UnixNano())
					}
				}
				mu.Unlock()
			}
		}
	}()

	_, err = session.Send(ctx, copilot.MessageOptions{
		Prompt:      buildPrompt(req.Messages),
		Attachments: attachments,
	})
	if err != nil {
		logger.Error("failed to send message", "error", err)
		metrics.RecordCompletion(req.Model, true, "error", time.Since(start))
		_ = sse.WriteDone()
		once.Do(func() { close(done) })
		return
	}

	// Bound the request by INACTIVITY, not an absolute clock. A long but actively
	// progressing task (e.g. xhigh reasoning driving several sub-agents) must not
	// be killed mid-work — the previous hard 15-minute cap did exactly that and
	// produced a truncated, result-less response. We now abort only after no SDK
	// event of ANY kind has arrived for idleTimeout (a genuine stall), with a
	// generous absoluteMax as a final safety ceiling. Heartbeats keep the TCP
	// connection warm but do NOT count as activity (they track writes via
	// lastWriteNano, not SDK events via lastActivityNano), so they cannot mask a
	// real stall.
	const idleTimeout = 10 * time.Minute
	const absoluteMax = 60 * time.Minute
	absoluteDeadline := time.After(absoluteMax)
	idleTicker := time.NewTicker(30 * time.Second)
	defer idleTicker.Stop()

	// finishOnTimeout closes the stream cleanly (flush any pending sub-agent
	// dropdowns, emit a short note, send the final chunk + [DONE]) so the client
	// receives a proper end instead of a truncated chunked body. Records the
	// completion exactly once, guarded by `finished`. Caller must NOT hold mu.
	finishOnTimeout := func(note string) {
		mu.Lock()
		if !finished {
			flushSubBuffers()
			emit(fmt.Sprintf("\n\n_%s_\n\n", note))
			_ = sse.WriteEvent(oai.ChatCompletionChunk{
				ID:      completionID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   req.Model,
				Choices: []oai.Choice{
					{
						Index:        0,
						Delta:        &oai.DeltaMessage{},
						FinishReason: oai.StringPtr("stop"),
					},
				},
			})
			_ = sse.WriteDone()
			finished = true
			metrics.RecordCompletion(req.Model, true, "timeout", time.Since(start))
		}
		mu.Unlock()
		once.Do(func() { close(done) })
	}

waitLoop:
	for {
		select {
		case <-done:
			break waitLoop
		case <-continueCh:
			// Main agent ended its turn after using sub-agents without
			// synthesizing. Send one follow-up in the SAME session (so the
			// CLI-side sub-agent results are still in context) to make it
			// produce the final answer. Capped at maxContinues.
			_, cerr := session.Send(ctx, copilot.MessageOptions{
				Prompt: "All research and sub-agent work above is complete. Using those results, write the full final answer for the user now. Do NOT start any new background or parallel agents — synthesize and respond directly in this message.",
			})
			if cerr != nil {
				logger.Error("auto-continue send failed", "error", cerr)
				mu.Lock()
				if !finished {
					flushSubBuffers()
					_ = sse.WriteEvent(oai.ChatCompletionChunk{
						ID:      completionID,
						Object:  "chat.completion.chunk",
						Created: created,
						Model:   req.Model,
						Choices: []oai.Choice{
							{
								Index:        0,
								Delta:        &oai.DeltaMessage{},
								FinishReason: oai.StringPtr("stop"),
							},
						},
					})
					_ = sse.WriteDone()
					finished = true
				}
				mu.Unlock()
				once.Do(func() { close(done) })
				break waitLoop
			}
		case <-idleTicker.C:
			// Periodic stall check: abort only when the SDK has been completely
			// silent for idleTimeout (no events at all). An active task resets
			// lastActivityNano on every event, so this never fires mid-work.
			if idleFor := time.Since(time.Unix(0, lastActivityNano.Load())); idleFor >= idleTimeout {
				logger.Warn("streaming idle timeout reached",
					"idle", idleFor.String(),
					"elapsed", time.Since(start).String(),
					"got_delta", gotDelta.Load(),
					"write_errors", writeErrors.Load(),
				)
				finishOnTimeout("Response ended early: the model was inactive for 10 minutes.")
				break waitLoop
			}
		case <-ctx.Done():
			logger.Warn("request context cancelled during streaming",
				"cause", ctx.Err(),
				"elapsed", time.Since(start).String(),
				"got_delta", gotDelta.Load(),
				"write_errors", writeErrors.Load(),
			)
			break waitLoop
		case <-absoluteDeadline:
			logger.Warn("streaming absolute timeout reached",
				"elapsed", time.Since(start).String(),
				"got_delta", gotDelta.Load(),
				"write_errors", writeErrors.Load(),
			)
			finishOnTimeout("Response ended: maximum duration (60 minutes) reached.")
			break waitLoop
		}
	}
}

func createSession(ctx context.Context, client *wrapper.Client, req *oai.ChatCompletionRequest, streaming bool) (*copilot.Session, error) {
	sysMsg := extractSystemMessage(req.Messages)
	return client.NewChatSession(ctx, req.Model, sysMsg, streaming, wrapper.ChatOptions{
		ReasoningEffort: req.ReasoningEffort,
		ContextTier:     req.ContextTier,
	})
}

// extractAttachments scans all messages for `image_url` and `file` content
// parts with inline data URIs and returns Copilot SDK blob attachments —
// the SDK accepts base64 bytes plus a MIME type directly via
// UserMessageAttachmentBlob, with no need to materialize files on disk.
//
// `image_url` parts only accept image/* MIME types — PDFs and other documents
// must be sent as `file` parts (matching the official OpenAI API). `file`
// parts accept any MIME the model can ingest. `file.file_id` references are
// not proxied and return an error.
func extractAttachments(messages []oai.Message, logger *slog.Logger) ([]copilot.Attachment, error) {
	var attachments []copilot.Attachment

	for _, msg := range messages {
		// image_url parts: images only.
		for _, img := range msg.Content.ImageParts() {
			url := img.ImageURL.URL

			if !strings.HasPrefix(url, "data:") {
				logger.Warn("skipping non-data image URL (not supported)", "url", truncate(url, 60))
				continue
			}

			mimeType, data, err := parseDataURI(url)
			if err != nil {
				return nil, fmt.Errorf("invalid image_url data URI: %w", err)
			}
			if !strings.HasPrefix(mimeType, "image/") {
				return nil, fmt.Errorf("image_url parts must use an image/* MIME type (got %q); use a `file` content part for documents like PDFs", mimeType)
			}

			attachments = append(attachments, &copilot.AttachmentBlob{
				Data:     base64.StdEncoding.EncodeToString(data),
				MIMEType: mimeType,
			})
			logger.Info("extracted attachment",
				"kind", "image",
				"mime", mimeType,
				"size", len(data),
			)
		}

		// file parts: any MIME, caller-supplied filename preferred.
		for _, fp := range msg.Content.FileParts() {
			file := fp.File
			if file.FileID != "" {
				return nil, fmt.Errorf("file.file_id is not supported by this server; embed the file inline via file.file_data as a `data:<mime>;base64,...` URI")
			}
			if file.FileData == "" {
				return nil, fmt.Errorf("file part requires file.file_data (a `data:<mime>;base64,...` URI)")
			}
			if !strings.HasPrefix(file.FileData, "data:") {
				return nil, fmt.Errorf("file.file_data must be a `data:<mime>;base64,...` URI")
			}

			mimeType, data, err := parseDataURI(file.FileData)
			if err != nil {
				return nil, fmt.Errorf("invalid file.file_data URI: %w", err)
			}
			if mimeType == "" {
				return nil, fmt.Errorf("file.file_data data URI is missing its MIME type")
			}

			blob := &copilot.AttachmentBlob{
				Data:     base64.StdEncoding.EncodeToString(data),
				MIMEType: mimeType,
			}
			if file.Filename != "" {
				dn := filepath.Base(file.Filename)
				blob.DisplayName = &dn
			}
			attachments = append(attachments, blob)
			logger.Info("extracted attachment",
				"kind", "file",
				"mime", mimeType,
				"size", len(data),
				"filename", file.Filename,
			)
		}
	}

	return attachments, nil
}

// parseDataURI parses a data URI (data:<mediatype>;base64,<data>) and returns
// the MIME type and decoded bytes. Returns an error for non-base64 or invalid URIs.
func parseDataURI(uri string) (mimeType string, data []byte, err error) {
	if !strings.HasPrefix(uri, "data:") {
		return "", nil, fmt.Errorf("not a data URI")
	}
	// data:<mediatype>;base64,<data>
	rest := uri[len("data:"):]
	semicolon := strings.Index(rest, ";")
	if semicolon < 0 {
		return "", nil, fmt.Errorf("invalid data URI: missing semicolon")
	}
	mimeType = rest[:semicolon]

	after := rest[semicolon+1:]
	if !strings.HasPrefix(after, "base64,") {
		return "", nil, fmt.Errorf("unsupported data URI encoding (expected base64)")
	}

	b64 := after[len("base64,"):]
	data, err = base64.StdEncoding.DecodeString(b64)
	if err != nil {
		// Retry with RawStdEncoding for unpadded base64.
		data, err = base64.RawStdEncoding.DecodeString(b64)
		if err != nil {
			return "", nil, fmt.Errorf("failed to decode base64: %w", err)
		}
	}
	return mimeType, data, nil
}

