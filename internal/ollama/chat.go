package ollama

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	copilot "github.com/github/copilot-sdk/go"

	wrapper "github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/metrics"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/observe"
)

const maxRequestBodySize = 50 * 1024 * 1024 // 50 MB

// Chat returns the handler for POST /api/chat.
func Chat(client *wrapper.Client, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}

		var req ChatRequest
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			WriteError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}

		req.Model = client.ResolveModel(req.Model)
		observe.From(r.Context()).SetRequest(req.Model, req.IsStreaming(), "")
		if req.Model == "" {
			WriteError(w, http.StatusBadRequest, "model is required")
			return
		}
		if len(req.Messages) == 0 {
			WriteError(w, http.StatusBadRequest, "messages is required")
			return
		}

		// Enrich logger with client identity for debugging disconnects
		reqLogger := logger.With(
			"remote_addr", r.RemoteAddr,
			"user_agent", r.UserAgent(),
		)

		if req.IsStreaming() {
			handleChatStreaming(r.Context(), w, client, &req, reqLogger)
		} else {
			handleChatNonStreaming(r.Context(), w, client, &req, reqLogger)
		}
	}
}

func handleChatNonStreaming(ctx context.Context, w http.ResponseWriter, client *wrapper.Client, req *ChatRequest, logger *slog.Logger) {
	start := time.Now()
	logger.Info("ollama chat request",
		"model", req.Model,
		"stream", false,
		"messages", len(req.Messages),
	)

	sysMsg := extractSystemMessage(req.Messages)
	session, err := client.NewChatSession(ctx, req.Model, sysMsg, false)
	if err != nil {
		logger.Error("failed to create session", "error", err)
		metrics.RecordCompletion(req.Model, false, "error", time.Since(start))
		WriteError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	defer client.ReleaseSession(session)
	defer observe.WatchSession(observe.From(ctx), session)()

	sendCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	reply, err := session.SendAndWait(sendCtx, copilot.MessageOptions{
		Prompt: buildPrompt(req.Messages),
	})
	if err != nil {
		logger.Error("failed to send message", "error", err)
		metrics.RecordCompletion(req.Model, false, "error", time.Since(start))
		WriteError(w, http.StatusInternalServerError, "failed to get completion")
		return
	}

	content := ""
	if reply != nil {
		if d, ok := reply.Data.(*copilot.AssistantMessageData); ok {
			content = d.Content
		}
	}

	duration := time.Since(start)
	metrics.RecordCompletion(req.Model, false, "success", duration)

	WriteJSON(w, http.StatusOK, ChatResponse{
		Model:         req.Model,
		CreatedAt:     NowRFC3339Milli(),
		Message:       Message{Role: "assistant", Content: content},
		Done:          true,
		DoneReason:    "stop",
		TotalDuration: duration.Nanoseconds(),
	})
}

func handleChatStreaming(ctx context.Context, w http.ResponseWriter, client *wrapper.Client, req *ChatRequest, logger *slog.Logger) {
	start := time.Now()
	logger.Info("ollama chat request",
		"model", req.Model,
		"stream", true,
		"messages", len(req.Messages),
	)

	sysMsg := extractSystemMessage(req.Messages)
	session, err := client.NewChatSession(ctx, req.Model, sysMsg, true)
	if err != nil {
		logger.Error("failed to create session", "error", err)
		metrics.RecordCompletion(req.Model, true, "error", time.Since(start))
		WriteError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	defer client.ReleaseSession(session)
	defer observe.WatchSession(observe.From(ctx), session)()

	ndjson, err := NewNDJSONWriter(w)
	if err != nil {
		metrics.RecordCompletion(req.Model, true, "error", time.Since(start))
		WriteError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}
	defer ndjson.Close()

	done := make(chan struct{})
	var once sync.Once
	var gotDelta atomic.Bool
	var writeErrors atomic.Int64

	unsubscribe := session.On(func(event copilot.SessionEvent) {
		switch d := event.Data.(type) {
		case *copilot.AssistantMessageDeltaData:
			gotDelta.Store(true)
			if d.DeltaContent != "" {
				if err := ndjson.WriteLine(ChatStreamChunk{
					Model:     req.Model,
					CreatedAt: NowRFC3339Milli(),
					Message:   Message{Role: "assistant", Content: d.DeltaContent},
					Done:      false,
				}); err != nil {
					writeErrors.Add(1)
					logger.Debug("NDJSON write error (delta)", "error", err)
				}
			}

		case *copilot.AssistantMessageData:
			if !gotDelta.Load() && d.Content != "" {
				if err := ndjson.WriteLine(ChatStreamChunk{
					Model:     req.Model,
					CreatedAt: NowRFC3339Milli(),
					Message:   Message{Role: "assistant", Content: d.Content},
					Done:      false,
				}); err != nil {
					writeErrors.Add(1)
					logger.Debug("NDJSON write error (message)", "error", err)
				}
			}

		case *copilot.SessionIdleData:
			duration := time.Since(start)
			metrics.RecordCompletion(req.Model, true, "success", duration)
			_ = ndjson.WriteLine(ChatStreamChunk{
				Model:         req.Model,
				CreatedAt:     NowRFC3339Milli(),
				Message:       Message{Role: "assistant", Content: ""},
				Done:          true,
				DoneReason:    "stop",
				TotalDuration: duration.Nanoseconds(),
			})
			once.Do(func() { close(done) })
		}
	})
	defer unsubscribe()

	_, err = session.Send(ctx, copilot.MessageOptions{
		Prompt: buildPrompt(req.Messages),
	})
	if err != nil {
		logger.Error("failed to send message", "error", err)
		metrics.RecordCompletion(req.Model, true, "error", time.Since(start))
		observe.From(ctx).Error("server_error", "failed to get completion: "+err.Error())
		once.Do(func() { close(done) })
		return
	}

	select {
	case <-done:
	case <-ctx.Done():
		logger.Warn("request context cancelled during streaming",
			"cause", ctx.Err(),
			"elapsed", time.Since(start).String(),
			"got_delta", gotDelta.Load(),
			"write_errors", writeErrors.Load(),
		)
	case <-time.After(5 * time.Minute):
		observe.From(ctx).Error("completion_timeout", "chat completion timed out")
		logger.Warn("streaming timeout reached",
			"elapsed", time.Since(start).String(),
			"got_delta", gotDelta.Load(),
			"write_errors", writeErrors.Load(),
		)
	}
}

// buildPrompt concatenates non-system messages into a single prompt.
func buildPrompt(messages []Message) string {
	var nonSystem []Message
	for _, m := range messages {
		if m.Role != "system" {
			nonSystem = append(nonSystem, m)
		}
	}

	if len(nonSystem) == 0 {
		return ""
	}
	if len(nonSystem) == 1 {
		return nonSystem[0].Content
	}

	var sb strings.Builder
	for _, m := range nonSystem {
		sb.WriteString(fmt.Sprintf("[%s]: %s\n\n", m.Role, m.Content))
	}
	return sb.String()
}

// extractSystemMessage returns the combined system messages.
func extractSystemMessage(messages []Message) string {
	var parts []string
	for _, m := range messages {
		if m.Role == "system" {
			parts = append(parts, m.Content)
		}
	}
	return strings.Join(parts, "\n")
}
