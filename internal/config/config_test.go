package config_test

import (
	"os"
	"testing"
	"time"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/config"
)

func TestLoad_Defaults(t *testing.T) {
	// Unset env vars that might interfere
	os.Unsetenv("PORT")
	os.Unsetenv("API_KEY")
	os.Unsetenv("LOG_LEVEL")
	os.Unsetenv("COPILOT_CLI_PATH")

	cfg := config.Load()

	if cfg.Port != "8080" {
		t.Errorf("expected default port 8080, got %s", cfg.Port)
	}
	if cfg.APIKey != "" {
		t.Errorf("expected empty API key, got %s", cfg.APIKey)
	}
	if cfg.LogLevel != "info" {
		t.Errorf("expected info log level, got %s", cfg.LogLevel)
	}
	if cfg.CopilotCLIPath != "" {
		t.Errorf("expected empty CLI path, got %s", cfg.CopilotCLIPath)
	}
	if cfg.ToolSessionTTL != 10*time.Minute {
		t.Errorf("expected default tool session TTL 10m, got %s", cfg.ToolSessionTTL)
	}
	if cfg.ToolSessionMaxParked != 256 {
		t.Errorf("expected default max parked 256, got %d", cfg.ToolSessionMaxParked)
	}
}

func TestLoad_CustomValues(t *testing.T) {
	os.Setenv("PORT", "9090")
	os.Setenv("API_KEY", "test-key")
	os.Setenv("LOG_LEVEL", "DEBUG")
	os.Setenv("COPILOT_CLI_PATH", "/usr/bin/copilot")
	os.Setenv("TOOL_SESSION_TTL", "30s")
	os.Setenv("TOOL_SESSION_MAX_PARKED", "8")
	defer func() {
		os.Unsetenv("PORT")
		os.Unsetenv("API_KEY")
		os.Unsetenv("LOG_LEVEL")
		os.Unsetenv("COPILOT_CLI_PATH")
		os.Unsetenv("TOOL_SESSION_TTL")
		os.Unsetenv("TOOL_SESSION_MAX_PARKED")
	}()

	cfg := config.Load()

	if cfg.Port != "9090" {
		t.Errorf("expected 9090, got %s", cfg.Port)
	}
	if cfg.APIKey != "test-key" {
		t.Errorf("expected test-key, got %s", cfg.APIKey)
	}
	if cfg.LogLevel != "debug" {
		t.Errorf("expected debug (lowercased), got %s", cfg.LogLevel)
	}
	if cfg.CopilotCLIPath != "/usr/bin/copilot" {
		t.Errorf("expected /usr/bin/copilot, got %s", cfg.CopilotCLIPath)
	}
	if cfg.ToolSessionTTL != 30*time.Second {
		t.Errorf("expected tool session TTL 30s, got %s", cfg.ToolSessionTTL)
	}
	if cfg.ToolSessionMaxParked != 8 {
		t.Errorf("expected max parked 8, got %d", cfg.ToolSessionMaxParked)
	}
}

func TestDefaultModel_Precedence(t *testing.T) {
	t.Setenv("DEFAULT_MODEL", "")
	if got := config.Load().DefaultModel; got != config.DefaultModel {
		t.Errorf("expected built-in default %q, got %q", config.DefaultModel, got)
	}

	t.Setenv("DEFAULT_MODEL", "gpt-6-luna")
	cfg := config.Load()
	if cfg.DefaultModel != "gpt-6-luna" {
		t.Errorf("expected env override gpt-6-luna, got %q", cfg.DefaultModel)
	}

	cfg.ApplyFlags("", "", "", "claude-sonnet-5")
	if cfg.DefaultModel != "claude-sonnet-5" {
		t.Errorf("expected flag override claude-sonnet-5, got %q", cfg.DefaultModel)
	}
}

func TestListenAddr(t *testing.T) {
	t.Setenv("HOST", "")
	t.Setenv("PORT", "9090")
	cfg := config.Load()
	if got := cfg.ListenAddr(); got != ":9090" {
		t.Errorf("default listen addr = %q, want :9090 (all interfaces)", got)
	}
	t.Setenv("HOST", "127.0.0.1")
	if got := config.Load().ListenAddr(); got != "127.0.0.1:9090" {
		t.Errorf("HOST listen addr = %q", got)
	}
	cfg.ApplyFlags("::1", "", "", "")
	if got := cfg.ListenAddr(); got != "[::1]:9090" {
		t.Errorf("--host listen addr = %q", got)
	}
}
