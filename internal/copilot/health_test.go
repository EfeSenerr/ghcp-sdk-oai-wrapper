package copilot

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	sdk "github.com/github/copilot-sdk/go"
)

// fakeHealthRuntime answers the JSON-RPC calls used by the health snapshot.
// results maps method → result; a missing method returns a JSON-RPC error.
func fakeHealthRuntime(t *testing.T, results map[string]any) *Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		for {
			size := 0
			for {
				line, err := r.ReadString('\n')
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
			if _, err := io.ReadFull(r, body); err != nil {
				return
			}
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(body, &req) != nil || len(req.ID) == 0 {
				continue
			}
			resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			if req.Method == "connect" {
				resp["result"] = map[string]any{"ok": true, "protocolVersion": 3, "version": "test"}
			} else if res, ok := results[req.Method]; ok {
				resp["result"] = res
			} else {
				resp["error"] = map[string]any{"code": -32603, "message": "unavailable: " + req.Method}
			}
			data, _ := json.Marshal(resp)
			if _, err := fmt.Fprintf(conn, "Content-Length: %d\r\n\r\n%s", len(data), data); err != nil {
				return
			}
		}
	}()
	inner := sdk.NewClient(&sdk.ClientOptions{Connection: sdk.URIConnection{URL: ln.Addr().String()}})
	t.Cleanup(func() {
		inner.ForceStop()
		ln.Close()
		<-done
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := inner.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return &Client{inner: inner, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestHealth_AuthenticatedWithQuota(t *testing.T) {
	reset := "2026-12-01T00:00:00Z"
	c := fakeHealthRuntime(t, map[string]any{
		"status.get":     map[string]any{"version": "1.0.112", "protocolVersion": 3},
		"auth.getStatus": map[string]any{"isAuthenticated": true, "login": "octocat", "authType": "user", "host": "https://github.com"},
		"account.getQuota": map[string]any{"quotaSnapshots": map[string]any{
			"premium_interactions": map[string]any{
				"entitlementRequests": 300, "usedRequests": 120, "remainingPercentage": 60,
				"isUnlimitedEntitlement": false, "overage": 0, "resetDate": reset,
				"overageAllowedWithExhaustedQuota": false, "usageAllowedWithExhaustedQuota": false,
			},
		}},
	})
	c.setModelCount(26)
	h := c.Health(context.Background(), true)
	if h.CLIVersion != "1.0.112" || !h.Authenticated || h.Login != "octocat" || h.ModelCount != 26 {
		t.Fatalf("health = %+v", h)
	}
	q, ok := h.Quota["premium_interactions"]
	if !ok || q.Entitlement != 300 || q.Used != 120 || q.RemainingPercentage != 60 || q.ResetDate == nil {
		t.Fatalf("quota = %+v", h.Quota)
	}
	if h.StatusError != "" || h.AuthError != "" || h.QuotaError != "" {
		t.Fatalf("unexpected errors: %+v", h)
	}
	// Cached reads must not hit the runtime and return the same snapshot.
	if again := c.Health(context.Background(), false); !again.CheckedAt.Equal(h.CheckedAt) {
		t.Fatal("cached snapshot was refreshed")
	}
}

func TestHealth_SignedOutSkipsQuota(t *testing.T) {
	c := fakeHealthRuntime(t, map[string]any{
		"status.get":     map[string]any{"version": "1.0.112", "protocolVersion": 3},
		"auth.getStatus": map[string]any{"isAuthenticated": false, "statusMessage": "Not logged in"},
	})
	h := c.Health(context.Background(), true)
	if h.Authenticated || h.AuthMessage != "Not logged in" || h.Quota != nil || h.QuotaError != "" {
		t.Fatalf("health = %+v", h)
	}
}

func TestHealth_FailuresAreReportedNotFatal(t *testing.T) {
	c := fakeHealthRuntime(t, map[string]any{})
	h := c.Health(context.Background(), true)
	if h.StatusError == "" || h.AuthError == "" || h.Authenticated || h.CheckedAt.IsZero() {
		t.Fatalf("health = %+v", h)
	}
}
