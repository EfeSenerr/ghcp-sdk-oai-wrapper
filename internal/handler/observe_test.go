package handler

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	copilot "github.com/github/copilot-sdk/go"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/observe"
)

func observedResume(t *testing.T, mode string, streaming bool) observe.Record {
	t.Helper()
	session, _ := toolUpdateTestSession(t, mode)
	registry := NewToolSessionRegistry(time.Minute, 10, func(*copilot.Session) {}, silentLogger())
	t.Cleanup(registry.Close)
	token := newToolSessionToken()
	callID := encodeToolCallID(token, 0)
	registry.store(token, session, map[string]string{callID: "pending-search"}, "")
	payload := map[string]any{
		"model": "test-model", "stream": streaming,
		"messages": []map[string]string{{"role": "tool", "tool_call_id": callID, "content": "synthetic result"}},
		"tools":    json.RawMessage(`[{"type":"function","function":{"name":"clipboard__copy"}}]`),
	}
	rec := observe.NewRecorder(10)
	h := observe.Middleware(rec, map[string]string{"/v1/chat/completions": "openai"})(
		ChatCompletions(&reasoningTestClient{}, registry, silentLogger()))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := reasoningTestRequest(t, payload).WithContext(ctx)
	req.Header.Set("User-Agent", "Raycast/1.0")
	h.ServeHTTP(httptest.NewRecorder(), req)
	records := rec.Recent(0)
	if len(records) != 1 {
		t.Fatalf("expected one record, got %d", len(records))
	}
	return records[0]
}

func TestObserve_ToolResumeRecordsMetadataOnly(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		got := observedResume(t, "emit-discovered", streaming)
		if got.Outcome != observe.OutcomeToolCalls || !got.ToolResume || got.Client != "Raycast" ||
			got.Model != "test-model" || got.Stream != streaming {
			t.Fatalf("stream=%t record = %+v", streaming, got)
		}
		if strings.Join(got.ToolCalls, ",") != "clipboard__copy" {
			t.Fatalf("tool names = %v", got.ToolCalls)
		}
		// The fixture's tool arguments carry this string; records must never hold payloads.
		if b, _ := json.Marshal(got); strings.Contains(string(b), "synthetic transcript") || strings.Contains(string(b), "synthetic result") {
			t.Fatalf("record leaked payload content: %s", b)
		}
	}
}

func TestObserve_SessionErrorRecorded(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		got := observedResume(t, "session-error", streaming)
		if got.Outcome != observe.OutcomeError || !strings.Contains(got.ErrorMessage, "synthetic model failure") {
			t.Fatalf("stream=%t record = %+v", streaming, got)
		}
	}
}
