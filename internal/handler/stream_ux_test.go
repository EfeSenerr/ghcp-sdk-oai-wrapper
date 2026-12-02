package handler

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	copilot "github.com/github/copilot-sdk/go"
)

func TestStreamRenderer_MainAgentTail(t *testing.T) {
	var out strings.Builder
	r := newStreamRenderer(func(s string) { out.WriteString(s) })
	r.delta("", "m1", "Let me check. ")
	r.message("", "m1", "Let me check. ")
	// Post-tool answer arriving as a final message without deltas.
	r.message("", "m2", "The answer is 42.")
	// Partially streamed message: only the tail is emitted.
	r.delta("", "m3", "Done")
	r.message("", "m3", "Done here.")
	if got, want := out.String(), "Let me check. The answer is 42.Done here."; got != want {
		t.Fatalf("stream = %q, want %q", got, want)
	}
}

func TestStreamRenderer_SubAgentDropdowns(t *testing.T) {
	var out strings.Builder
	r := newStreamRenderer(func(s string) { out.WriteString(s) })
	r.subStarted("a", "Explore", "look at X")
	r.subStarted("b", "Research", "")
	r.delta("a", "a1", "intro")
	r.delta("b", "b1", "partial-b")
	r.message("a", "a1", "intro")
	r.message("a", "a2", "findings A")
	if strings.Contains(out.String(), "intro") || strings.Contains(out.String(), "partial-b") {
		t.Fatalf("sub-agent output must not stream live: %q", out.String())
	}
	r.subCompleted("a")
	wantA := "\n\n<details>\n<summary>Explore #1 — findings (click to expand)</summary>\n\nintro\n\nfindings A\n\n</details>\n\n"
	if !strings.HasSuffix(out.String(), wantA) {
		t.Fatalf("dropdown A missing or malformed: %q", out.String())
	}
	// Agent b never sent a final message: its deltas are the fallback, and it
	// is flushed before the main agent's synthesis.
	r.message("", "m1", "Synthesis.")
	wantB := "\n\n<details>\n<summary>Research #2 — findings (click to expand)</summary>\n\npartial-b\n\n</details>\n\n"
	if !strings.HasSuffix(out.String(), wantB+"Synthesis.") {
		t.Fatalf("dropdown B must precede the synthesis: %q", out.String())
	}
	r.flushAll()
	r.subCompleted("a")
	if strings.Count(out.String(), "<details>") != 2 {
		t.Fatalf("dropdowns must be emitted exactly once: %q", out.String())
	}
	if !strings.Contains(out.String(), "**Sub-agent #1 started: Explore** — look at X") {
		t.Fatalf("missing start marker: %q", out.String())
	}
}

func TestStreamRenderer_UnnamedAgentsUseStartOrder(t *testing.T) {
	var out strings.Builder
	r := newStreamRenderer(func(s string) { out.WriteString(s) })
	r.subStarted("", "First", "")
	r.subStarted("", "Second", "")
	r.message("x", "x1", "one")
	r.message("y", "y1", "two")
	r.flushAll()
	if !strings.Contains(out.String(), "<summary>First #1 — ") || !strings.Contains(out.String(), "<summary>Second #2 — ") {
		t.Fatalf("labels not matched by start order: %q", out.String())
	}
}

func TestStreamRenderer_NeedsContinue(t *testing.T) {
	r := newStreamRenderer(func(string) {})
	r.delta("", "m0", "plain answer")
	if r.needsContinue() {
		t.Fatal("no sub-agents ran")
	}
	r.subStarted("a", "Explore", "")
	r.message("a", "a1", "findings")
	r.message("", "m1", "Waiting for the agents.")
	if !r.needsContinue() {
		t.Fatal("short reply after sub-agents must trigger a continue")
	}
	r.message("", "m2", strings.Repeat("x", minSynthesisChars))
	if r.needsContinue() {
		t.Fatal("a full synthesis must not trigger a continue")
	}
}

// scriptedStreamSession starts a fake Copilot runtime whose n-th session.send
// replies with script(n) as session events.
func scriptedStreamSession(t *testing.T, script func(send int) []copilot.SessionEvent) (*copilot.Session, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var sends atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(v any) bool {
			data, err := json.Marshal(v)
			if err != nil {
				t.Error(err)
				return false
			}
			_, err = fmt.Fprintf(conn, "Content-Length: %d\r\n\r\n%s", len(data), data)
			return err == nil
		}
		reader := bufio.NewReader(conn)
		for {
			size := 0
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				line = strings.TrimSpace(line)
				if line == "" {
					break
				}
				if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
					size, _ = strconv.Atoi(strings.TrimSpace(v))
				}
			}
			body := make([]byte, size)
			if _, err := io.ReadFull(reader, body); err != nil {
				return
			}
			var request toolUpdateRPCRequest
			if err := json.Unmarshal(body, &request); err != nil || len(request.ID) == 0 {
				continue
			}
			result := any(map[string]any{})
			switch request.Method {
			case "connect":
				result = map[string]any{"ok": true, "protocolVersion": 3, "version": "test"}
			case "session.create":
				result = map[string]any{"sessionId": "test-session"}
			case "session.send":
				result = map[string]any{"messageId": "test-message"}
			}
			if !write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}) {
				return
			}
			if request.Method != "session.send" {
				continue
			}
			for _, event := range script(int(sends.Add(1))) {
				if event.Data == nil {
					time.Sleep(100 * time.Millisecond) // nil Data = pause
					continue
				}
				if !write(map[string]any{
					"jsonrpc": "2.0", "method": "session.event",
					"params": map[string]any{"sessionId": "test-session", "event": event},
				}) {
					return
				}
			}
		}
	}()
	client := copilot.NewClient(&copilot.ClientOptions{Connection: copilot.URIConnection{URL: listener.Addr().String()}})
	t.Cleanup(func() {
		client.ForceStop()
		listener.Close()
		<-done
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := client.CreateSession(ctx, &copilot.SessionConfig{
		SessionID:           "test-session",
		Model:               "test-model",
		Streaming:           copilot.Bool(true),
		OnPermissionRequest: copilot.PermissionHandler.ApproveAll,
	})
	if err != nil {
		t.Fatal(err)
	}
	return session, &sends
}

func streamEvent(agentID string, data copilot.SessionEventData) copilot.SessionEvent {
	e := copilot.SessionEvent{ID: fmt.Sprintf("e-%d", time.Now().UnixNano()), Timestamp: time.Now(), Data: data}
	if agentID != "" {
		e.AgentID = &agentID
	}
	return e
}

func runScriptedStream(t *testing.T, session *copilot.Session) string {
	t.Helper()
	payload := map[string]any{
		"model": "test-model", "stream": true,
		"messages": []map[string]string{{"role": "user", "content": "research X and Y"}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rec := httptest.NewRecorder()
	ChatCompletions(&completionEventClient{session: session}, nil, silentLogger()).ServeHTTP(rec, reasoningTestRequest(t, payload).WithContext(ctx))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// streamText concatenates the content deltas of an SSE body.
func streamText(t *testing.T, body string) string {
	t.Helper()
	var sb strings.Builder
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content *string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("bad chunk %q: %v", data, err)
		}
		for _, c := range chunk.Choices {
			if c.Delta.Content != nil {
				sb.WriteString(*c.Delta.Content)
			}
		}
	}
	return sb.String()
}

func TestStreaming_SubAgentsAutoContinue(t *testing.T) {
	session, sends := scriptedStreamSession(t, func(send int) []copilot.SessionEvent {
		if send == 1 {
			return []copilot.SessionEvent{
				streamEvent("", &copilot.AssistantMessageDeltaData{MessageID: "m1", DeltaContent: "Dispatching."}),
				streamEvent("", &copilot.AssistantMessageData{MessageID: "m1", Content: "Dispatching."}),
				streamEvent("", &copilot.SubagentStartedData{AgentDisplayName: "Explore", ToolCallID: "t1"}),
				streamEvent("sub-1", &copilot.AssistantMessageDeltaData{MessageID: "s1", DeltaContent: "X is"}),
				streamEvent("sub-1", &copilot.AssistantMessageData{MessageID: "s1", Content: "X is great"}),
				streamEvent("sub-1", &copilot.SubagentCompletedData{AgentDisplayName: "Explore"}),
				streamEvent("", &copilot.SessionIdleData{}),
			}
		}
		return []copilot.SessionEvent{
			streamEvent("", &copilot.AssistantMessageData{MessageID: "m2", Content: "Final synthesis."}),
			streamEvent("", &copilot.SessionIdleData{}),
		}
	})
	body := runScriptedStream(t, session)
	if sends.Load() != 2 {
		t.Fatalf("expected one auto-continue send, got %d sends", sends.Load())
	}
	text := streamText(t, body)
	want := "\n\n<details>\n<summary>Explore #1 — findings (click to expand)</summary>\n\nX is great\n\n</details>\n\n"
	if strings.Count(text, want) != 1 || !strings.HasSuffix(text, "_Synthesizing results…_\n\nFinal synthesis.") {
		t.Fatalf("unexpected stream text: %q", text)
	}
	if strings.Count(body, `"finish_reason":"stop"`) != 1 || strings.Count(body, "data: [DONE]") != 1 {
		t.Fatalf("stream must terminate exactly once: %s", body)
	}
}

func TestStreaming_HeartbeatAndIdleTimeout(t *testing.T) {
	defer func(hb, idle, check time.Duration) {
		streamHeartbeatInterval, streamIdleTimeout, streamIdleCheckInterval = hb, idle, check
	}(streamHeartbeatInterval, streamIdleTimeout, streamIdleCheckInterval)
	streamHeartbeatInterval, streamIdleTimeout, streamIdleCheckInterval = 50*time.Millisecond, 400*time.Millisecond, 20*time.Millisecond

	session, _ := scriptedStreamSession(t, func(int) []copilot.SessionEvent {
		// A sub-agent finishes but the session never goes idle.
		return []copilot.SessionEvent{
			streamEvent("sub-1", &copilot.AssistantMessageData{MessageID: "s1", Content: "partial findings"}),
		}
	})
	body := runScriptedStream(t, session)
	if !strings.Contains(body, ": keepalive\n\n") {
		t.Fatalf("missing heartbeat comment: %s", body)
	}
	text := streamText(t, body)
	if !strings.Contains(text, "partial findings\n\n</details>") || !strings.Contains(text, "inactive for") {
		t.Fatalf("timeout must flush dropdowns and explain: %q", text)
	}
	if strings.Count(body, `"finish_reason":"stop"`) != 1 || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("timeout must end the stream cleanly: %s", body)
	}
}
