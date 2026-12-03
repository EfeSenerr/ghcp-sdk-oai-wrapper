package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	copilot "github.com/github/copilot-sdk/go"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/metrics"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/oai"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/observe"
)

const maxRequestBodySize = 50 * 1024 * 1024 // 50 MB

type chatClient interface {
	modelLister
	ResolveModel(string) string
	NewChatSessionWithTools(context.Context, string, string, bool, []copilot.Tool, string, string) (*copilot.Session, error)
	ReleaseSession(*copilot.Session)
}

// ChatCompletions returns the handler for POST /v1/chat/completions. The
// registry holds parked tool sessions for faithful OpenAI tool round-trips; it
// may be nil when tool-calling is not needed (e.g. in tests exercising the
// method guard).
func ChatCompletions(client chatClient, registry *ToolSessionRegistry, logger *slog.Logger, opts ...ChatOption) http.HandlerFunc {
	var o chatOptions
	for _, opt := range opts {
		opt(&o)
	}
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

		if o.ignoreClientTools && len(req.Tools) > 0 {
			logger.Debug("ignoring client tools; using Copilot built-in tools", "tools", len(req.Tools))
			req.Tools = nil
		}

		req.Model = client.ResolveModel(req.Model)
		dropAutoModelKnobs(&req, logger)
		observe.From(r.Context()).SetRequest(req.Model, req.Stream, requestedReasoningEffort(&req))
		if req.Model == "" {
			oai.WriteError(w, http.StatusBadRequest, "model is required", "invalid_request_error")
			return
		}
		if len(req.Messages) == 0 {
			oai.WriteError(w, http.StatusBadRequest, "messages is required", "invalid_request_error")
			return
		}
		if err := validateContextTier(&req); err != nil {
			oai.WriteError(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
			return
		}

		// Agentic streams (built-in tools, sub-agents) may run far longer than a
		// plain completion; handleStreaming bounds them with an inactivity
		// watchdog and streamAbsoluteMax instead of completionTimeout.
		timeout := completionTimeout
		if req.Stream && !hasToolResults(req.Messages) && !requestHasTools(&req) {
			timeout = streamAbsoluteMax + time.Minute
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		r = r.WithContext(ctx)

		// Enrich logger with client identity for debugging disconnects
		reqLogger := logger.With(
			"remote_addr", r.RemoteAddr,
			"user_agent", r.UserAgent(),
		)

		// Tool resume: trailing results echo the tool_call IDs minted in the
		// latest round. Tool declarations need not be repeated on resume. We
		// decode the parking token, resolve the pending call(s) on the same live
		// session, and continue the original agent loop to its answer. A missing
		// or expired parked session yields HTTP 409 (there is no replay fallback).
		if hasToolResults(req.Messages) {
			if req.Stream {
				handleToolResumeStreaming(r.Context(), w, registry, &req, reqLogger)
			} else {
				handleToolResumeNonStreaming(r.Context(), w, registry, &req, reqLogger)
			}
			return
		}

		if err := validateReasoningEffort(r.Context(), client, &req); err != nil {
			if errors.Is(err, errInvalidReasoningEffort) {
				oai.WriteError(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
			} else {
				reqLogger.Error("failed to validate reasoning effort", "model", req.Model, "error", err)
				oai.WriteError(w, http.StatusInternalServerError, "failed to validate reasoning effort", "server_error")
			}
			return
		}

		// New-turn tool emission: any historical results belong to completed
		// rounds, so the model may respond with fresh tool_calls. This path
		// registers declaration-only tools, intercepts the SDK's pending tool
		// requests, and parks the live session for the follow-up turn.
		if requestHasTools(&req) {
			if req.Stream {
				handleToolEmitStreaming(r.Context(), w, client, registry, &req, reqLogger)
			} else {
				handleToolEmitNonStreaming(r.Context(), w, client, registry, &req, reqLogger)
			}
			return
		}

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

func handleNonStreaming(ctx context.Context, w http.ResponseWriter, client chatClient, req *oai.ChatCompletionRequest, logger *slog.Logger) {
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
	observe.From(ctx).SetAttachments(len(attachments))

	prompt := buildPrompt(req.Messages)
	session, err := createSession(ctx, client, req, false, nil)
	if err != nil {
		logger.Error("failed to create session", "error", err)
		metrics.RecordCompletion(req.Model, false, "error", time.Since(start))
		writeCompletionOperationError(ctx, w, nil, "failed to create session", logger)
		return
	}
	defer client.ReleaseSession(session)
	defer observe.WatchSession(observe.From(ctx), session)()

	sendCtx, cancel := context.WithTimeout(ctx, completionTimeout)
	defer cancel()

	reply, err := session.SendAndWait(sendCtx, copilot.MessageOptions{
		Prompt:      prompt,
		Attachments: attachments,
	})
	if err != nil {
		logger.Error("failed to send message", "error", err)
		metrics.RecordCompletion(req.Model, false, "error", time.Since(start))
		writeCompletionOperationError(sendCtx, w, nil, "failed to get completion", logger)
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

func handleStreaming(ctx context.Context, w http.ResponseWriter, client chatClient, req *oai.ChatCompletionRequest, logger *slog.Logger) {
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
	observe.From(ctx).SetAttachments(len(attachments))

	sse, err := oai.NewSSEWriter(w)
	if err != nil {
		metrics.RecordCompletion(req.Model, true, "error", time.Since(start))
		oai.WriteError(w, http.StatusInternalServerError, "streaming not supported", "server_error")
		return
	}
	defer sse.Close()

	prompt := buildPrompt(req.Messages)
	session, err := createSession(ctx, client, req, true, nil)
	if err != nil {
		logger.Error("failed to create session", "error", err)
		metrics.RecordCompletion(req.Model, true, "error", time.Since(start))
		writeCompletionOperationError(ctx, w, sse, "failed to create session", logger)
		return
	}
	defer client.ReleaseSession(session)
	defer observe.WatchSession(observe.From(ctx), session)()

	completionID := oai.NewCompletionID()
	created := oai.NowUnix()

	state := newCompletionState()
	var gotDelta atomic.Bool
	var writeErrors atomic.Int64
	heartbeat, idleTimeout, idleCheckEvery, absoluteMax := streamHeartbeatInterval, streamIdleTimeout, streamIdleCheckInterval, streamAbsoluteMax

	// mu serializes the SDK callback, the heartbeat and the wait loop: every
	// SSE write and all renderer state below are guarded by it.
	var mu sync.Mutex
	finished := false // a terminal chunk + [DONE] (or an error) was written
	// lastWrite tracks SSE writes (for the heartbeat); lastActivity tracks SDK
	// events (for the inactivity watchdog), so heartbeats cannot mask a stall.
	var lastWrite, lastActivity atomic.Int64
	lastWrite.Store(time.Now().UnixNano())
	lastActivity.Store(time.Now().UnixNano())

	writeChunk := func(delta *oai.DeltaMessage, finishReason *string) {
		if err := sse.WriteEvent(oai.ChatCompletionChunk{
			ID:      completionID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   req.Model,
			Choices: []oai.Choice{{Index: 0, Delta: delta, FinishReason: finishReason}},
		}); err != nil {
			writeErrors.Add(1)
			logger.Debug("SSE write error", "error", err)
		}
		lastWrite.Store(time.Now().UnixNano())
	}
	emit := func(text string) {
		if text != "" {
			writeChunk(&oai.DeltaMessage{Content: &text}, nil)
		}
	}
	render := newStreamRenderer(emit)
	// finishStream flushes pending sub-agent dropdowns and terminates the
	// stream exactly once. Caller must hold mu.
	finishStream := func(note string) bool {
		if finished {
			return false
		}
		render.flushAll()
		if note != "" {
			emit("\n\n_" + note + "_\n\n")
		}
		writeChunk(&oai.DeltaMessage{}, oai.StringPtr("stop"))
		_ = sse.WriteDone()
		finished = true
		return true
	}

	// Send the initial chunk with role
	writeChunk(&oai.DeltaMessage{Role: "assistant"}, nil)

	// Auto-continue: if the main agent dispatched sub-agents and then ended its
	// turn without synthesizing, the wait loop sends one follow-up in the same
	// session (which still holds the sub-agent results) instead of finishing.
	const maxContinues = 1
	continues := 0
	continueCh := make(chan struct{}, 1)

	unsubscribe := session.On(func(event copilot.SessionEvent) {
		mu.Lock()
		defer mu.Unlock()
		lastActivity.Store(time.Now().UnixNano())
		if finished || state.failed() {
			return
		}
		agentID := ""
		if event.AgentID != nil {
			agentID = *event.AgentID
		}
		switch d := event.Data.(type) {
		case *copilot.SessionErrorData:
			state.fail(event, d)
		case *copilot.AssistantMessageDeltaData:
			if agentID == "" {
				gotDelta.Store(true)
			}
			render.delta(agentID, d.MessageID, d.DeltaContent)
		case *copilot.AssistantMessageData:
			render.message(agentID, d.MessageID, d.Content)
		case *copilot.SubagentStartedData:
			render.subStarted(agentID, d.AgentDisplayName, d.AgentDescription)
		case *copilot.SubagentCompletedData:
			render.subCompleted(agentID)
		case *copilot.SubagentFailedData:
			render.subFailed(d.AgentDisplayName, d.Error)
		case *copilot.SessionIdleData:
			if agentID != "" {
				return
			}
			render.flushAll()
			if render.needsContinue() && continues < maxContinues {
				continues++
				logger.Info("auto-continue: sub-agents ran without main-agent synthesis; nudging",
					"continues", continues, "main_chars_since_sub", render.mainCharsSinceSub)
				emit("\n\n_Synthesizing results…_\n\n")
				select {
				case continueCh <- struct{}{}:
				default:
				}
				return
			}
			state.finish()
		}
	})
	defer unsubscribe()

	// Heartbeat: SSE comments keep the connection warm while sub-agent output
	// is buffered (no deltas reach the client), so idle timeouts on ingresses
	// or clients do not cut the stream. Clients ignore comment lines.
	hbStop := make(chan struct{})
	defer close(hbStop)
	go func() {
		t := time.NewTicker(heartbeat)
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
				if time.Since(time.Unix(0, lastWrite.Load())) >= heartbeat {
					if err := sse.WriteComment("keepalive"); err != nil {
						writeErrors.Add(1)
						logger.Debug("SSE heartbeat error", "error", err)
					} else {
						lastWrite.Store(time.Now().UnixNano())
					}
				}
				mu.Unlock()
			}
		}
	}()

	_, err = session.Send(ctx, copilot.MessageOptions{
		Prompt:      prompt,
		Attachments: attachments,
	})
	if err != nil {
		mu.Lock()
		defer mu.Unlock()
		finished = true
		if state.failResponse(ctx, w, sse, req, start, logger) {
			return
		}
		logger.Error("failed to send message", "error", err)
		metrics.RecordCompletion(req.Model, true, "error", time.Since(start))
		writeCompletionOperationError(ctx, w, sse, "failed to get completion", logger)
		return
	}

	// Bound the request by inactivity, not wall-clock time: a long but active
	// agentic run (deep reasoning driving several sub-agents) must not be cut
	// off, while a stalled one still ends. streamAbsoluteMax is a final
	// ceiling. Both end the stream cleanly (dropdowns, final chunk, [DONE]).
	absoluteDeadline := time.NewTimer(absoluteMax)
	defer absoluteDeadline.Stop()
	idleCheck := time.NewTicker(idleCheckEvery)
	defer idleCheck.Stop()
	finishOnTimeout := func(note, cause string) {
		logger.Warn("streaming "+cause+" timeout reached",
			"elapsed", time.Since(start).String(),
			"got_delta", gotDelta.Load(),
			"write_errors", writeErrors.Load(),
		)
		mu.Lock()
		defer mu.Unlock()
		if finishStream(note) {
			metrics.RecordCompletion(req.Model, true, "timeout", time.Since(start))
		}
	}

	for {
		select {
		case <-state.done:
			mu.Lock()
			defer mu.Unlock()
			if state.failResponse(ctx, w, sse, req, start, logger) {
				finished = true
				return
			}
			if finishStream("") {
				metrics.RecordCompletion(req.Model, true, "success", time.Since(start))
			}
			return
		case <-continueCh:
			_, cerr := session.Send(ctx, copilot.MessageOptions{
				Prompt: "All research and sub-agent work above is complete. Using those results, write the full final answer for the user now. Do NOT start any new background or parallel agents — synthesize and respond directly in this message.",
			})
			if cerr != nil {
				logger.Error("auto-continue send failed", "error", cerr)
				mu.Lock()
				finishStream("")
				mu.Unlock()
				metrics.RecordCompletion(req.Model, true, "success", time.Since(start))
				return
			}
		case <-idleCheck.C:
			if idle := time.Since(time.Unix(0, lastActivity.Load())); idle >= idleTimeout {
				finishOnTimeout(fmt.Sprintf("Response ended early: the model was inactive for %s.", humanDuration(idleTimeout)), "idle")
				return
			}
		case <-absoluteDeadline.C:
			finishOnTimeout(fmt.Sprintf("Response ended: maximum duration (%s) reached.", humanDuration(absoluteMax)), "absolute")
			return
		case <-ctx.Done():
			mu.Lock()
			defer mu.Unlock()
			if !finished {
				finished = true
				state.failResponse(ctx, w, sse, req, start, logger.With("got_delta", gotDelta.Load(), "write_errors", writeErrors.Load()))
			}
			return
		}
	}
}

func createSession(ctx context.Context, client chatClient, req *oai.ChatCompletionRequest, streaming bool, tools []copilot.Tool) (*copilot.Session, error) {
	sysMsg := extractSystemMessage(req.Messages)
	return client.NewChatSessionWithTools(ctx, req.Model, sysMsg, streaming, tools, requestedReasoningEffort(req), req.ContextTier)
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
				Data:     copilot.String(base64.StdEncoding.EncodeToString(data)),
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
				Data:     copilot.String(base64.StdEncoding.EncodeToString(data)),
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
