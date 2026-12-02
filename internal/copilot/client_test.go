package copilot

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	sdk "github.com/github/copilot-sdk/go"
	"github.com/github/copilot-sdk/go/rpc"
)

func TestMain(m *testing.M) {
	if marker := os.Getenv("GHCP_TEST_CLI_MARKER"); marker != "" {
		if err := os.WriteFile(marker, []byte(os.Args[0]), 0600); err != nil {
			os.Exit(2)
		}
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestClientStart_CLIPath(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, explicit := range []bool{false, true} {
		name := "PATH"
		if explicit {
			name = "explicit"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cliName := "copilot"
			if explicit {
				cliName = "custom-copilot"
			}
			if runtime.GOOS == "windows" {
				cliName += ".exe"
			}
			cli := filepath.Join(dir, cliName)
			if err := os.Symlink(executable, cli); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(dir, "started")
			t.Setenv("GHCP_TEST_CLI_MARKER", marker)
			t.Setenv("PATH", dir)
			t.Setenv("COPILOT_CLI_PATH", "")

			cliPath := ""
			if explicit {
				cliPath = cli
			}
			client := NewClient(cliPath, "", "", slog.New(slog.NewTextHandler(io.Discard, nil)))
			defer client.Stop()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := client.Start(ctx); err == nil {
				t.Fatal("expected the test CLI to exit before completing the handshake")
			}
			started, err := os.ReadFile(marker)
			if err != nil {
				t.Fatalf("CLI was not started: %v", err)
			}
			want := "copilot"
			if explicit {
				want = cli
			}
			if string(started) != want {
				t.Errorf("started %q, want %q", started, want)
			}
		})
	}
}

func TestClientStart_MissingCLI(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("COPILOT_CLI_PATH", "")
	client := NewClient("", "", "", slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer client.Stop()
	if err := client.Start(context.Background()); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("expected a missing executable error, got %v", err)
	}
}

func TestChatSessionConfig_ReasoningEffort(t *testing.T) {
	client := &Client{workDir: t.TempDir()}
	tests := []struct {
		name      string
		effort    string
		streaming bool
		tools     []sdk.Tool
	}{
		{name: "default"},
		{name: "explicit with streaming tools", effort: "high", streaming: true, tools: []sdk.Tool{{Name: "lookup"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := client.chatSessionConfig("test-model", "system", tt.streaming, tt.tools, tt.effort)
			if cfg.ReasoningEffort != tt.effort {
				t.Errorf("SDK effort = %q, want %q", cfg.ReasoningEffort, tt.effort)
			}
			if cfg.Streaming == nil || *cfg.Streaming != tt.streaming {
				t.Errorf("streaming not preserved: %v", cfg.Streaming)
			}
			if len(cfg.Tools) != len(tt.tools) || len(cfg.AvailableTools) != len(tt.tools) {
				t.Fatalf("caller tools not preserved: %+v", cfg)
			}
			for i, tool := range tt.tools {
				if cfg.Tools[i].Name != tool.Name || cfg.AvailableTools[i] != tool.Name {
					t.Errorf("caller tool %q not available", tool.Name)
				}
			}
		})
	}
}

func TestChatSessionConfig_AgenticWithoutCallerTools(t *testing.T) {
	client := &Client{workDir: t.TempDir()}
	cfg := client.chatSessionConfig("test-model", "be brief", true, nil, "")
	if cfg.AvailableTools != nil {
		t.Errorf("built-in tools must stay enabled (nil allowlist), got %v", cfg.AvailableTools)
	}
	if cfg.IncludeSubAgentStreamingEvents == nil || !*cfg.IncludeSubAgentStreamingEvents {
		t.Error("sub-agent streaming events must be forwarded")
	}
	if cfg.SystemMessage == nil || cfg.SystemMessage.Mode != "append" {
		t.Fatalf("system message must append to the Copilot prompt: %+v", cfg.SystemMessage)
	}
	if !strings.HasPrefix(cfg.SystemMessage.Content, baseSystemInstruction) || !strings.HasSuffix(cfg.SystemMessage.Content, "\n\nbe brief") {
		t.Errorf("unexpected appended content: %q", cfg.SystemMessage.Content)
	}

	withTools := client.chatSessionConfig("test-model", "be brief", true, []sdk.Tool{{Name: "lookup"}}, "")
	if withTools.SystemMessage.Mode != "replace" || withTools.SystemMessage.Content != "be brief" {
		t.Errorf("caller-tool sessions keep the replace prompt: %+v", withTools.SystemMessage)
	}
}

func TestApplyModelDefaults(t *testing.T) {
	longContext := &sdk.ModelBilling{TokenPrices: &rpc.ModelBillingTokenPrices{LongContext: &rpc.ModelBillingTokenPricesLongContext{}}}
	models := []sdk.ModelInfo{
		{ID: "tiered", Billing: longContext, Capabilities: sdk.ModelCapabilities{Supports: sdk.ModelSupports{ReasoningEffort: true}}, SupportedReasoningEfforts: []string{"low", "medium", "high"}},
		{ID: "no-high", Capabilities: sdk.ModelCapabilities{Supports: sdk.ModelSupports{ReasoningEffort: true}}, SupportedReasoningEfforts: []string{"low", "medium"}},
		{ID: "plain"},
	}
	client := &Client{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		inner:  sdk.NewClient(&sdk.ClientOptions{OnListModels: func(context.Context) ([]sdk.ModelInfo, error) { return models, nil }}),
	}
	tests := []struct {
		model, effort, tier  string
		wantEffort, wantTier string
	}{
		{model: "tiered", wantEffort: "high", wantTier: "long_context"},
		{model: "tiered", effort: "low", tier: "default", wantEffort: "low", wantTier: "default"},
		{model: "no-high"},
		{model: "no-high", effort: "medium", wantEffort: "medium"},
		{model: "plain", tier: "long_context"},
		{model: "unknown"},
		{model: "auto", effort: "high", tier: "long_context"},
		{model: "Auto", effort: "high"},
	}
	for _, tt := range tests {
		t.Run(tt.model+"/"+tt.effort+"/"+tt.tier, func(t *testing.T) {
			cfg := &sdk.SessionConfig{Model: tt.model, ReasoningEffort: tt.effort}
			client.applyModelDefaults(context.Background(), cfg, tt.tier)
			if cfg.ReasoningEffort != tt.wantEffort || string(cfg.ContextTier) != tt.wantTier {
				t.Errorf("got effort %q tier %q, want %q / %q", cfg.ReasoningEffort, cfg.ContextTier, tt.wantEffort, tt.wantTier)
			}
		})
	}
}
