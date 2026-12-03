package config

import (
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds the application configuration.
type Config struct {
	// Host is the interface the HTTP server binds to. Empty binds all
	// interfaces; use 127.0.0.1 to accept only local clients.
	Host string
	// Port is the HTTP server listen port.
	Port string
	// AdminAddr is the loopback host:port of the optional admin API. The admin
	// API is enabled only when both AdminAddr and AdminToken are set.
	AdminAddr string
	// AdminToken is the bearer token required by the admin API.
	AdminToken string
	// ExitWithParent shuts the server down when its parent process exits, so
	// a supervising app never leaves an orphaned server holding the port.
	ExitWithParent bool
	// APIKey is the optional Bearer token for authenticating API requests.
	// If empty, authentication is disabled.
	APIKey string
	// LogLevel controls logging verbosity ("debug", "info", "warn", "error").
	LogLevel string
	// CopilotCLIPath is the path to the Copilot CLI executable.
	CopilotCLIPath string
	// GitHubToken is a GitHub token with Copilot scope for headless authentication.
	GitHubToken string
	// Mode selects the API surface: "openai" or "ollama".
	Mode string
	// ToolSessionTTL bounds how long a parked tool session (a live Copilot
	// session awaiting the client's tool results between turn-1 and turn-2 of an
	// OpenAI tool round-trip) is retained before it is evicted and torn down.
	ToolSessionTTL time.Duration
	// DefaultModel is the model used when a request does not specify one.
	DefaultModel string
	// ToolSessionMaxParked caps the number of concurrently parked tool sessions.
	// When the cap is reached the oldest parked session is evicted.
	ToolSessionMaxParked int
	// IgnoreClientTools drops caller-declared OpenAI tools so requests always
	// use Copilot's built-in tools and sub-agents (IGNORE_CLIENT_TOOLS=true).
	IgnoreClientTools bool
}

// DefaultModel is the built-in fallback model: fast (sub-second time to first
// token), in the cheapest price tier, and strong at summarisation.
const DefaultModel = "claude-haiku-5.5"

// Load reads configuration from environment variables.
func Load() *Config {
	return &Config{
		Host:                 os.Getenv("HOST"),
		Port:                 envOrDefault("PORT", "8080"),
		AdminAddr:            os.Getenv("ADMIN_ADDR"),
		AdminToken:           os.Getenv("ADMIN_TOKEN"),
		ExitWithParent:       os.Getenv("EXIT_WITH_PARENT") == "true",
		APIKey:               os.Getenv("API_KEY"),
		LogLevel:             strings.ToLower(envOrDefault("LOG_LEVEL", "info")),
		CopilotCLIPath:       os.Getenv("COPILOT_CLI_PATH"),
		GitHubToken:          os.Getenv("GITHUB_TOKEN"),
		Mode:                 strings.ToLower(envOrDefault("MODE", "openai")),
		DefaultModel:         envOrDefault("DEFAULT_MODEL", DefaultModel),
		ToolSessionTTL:       envDurationOrDefault("TOOL_SESSION_TTL", 10*time.Minute),
		ToolSessionMaxParked: envIntOrDefault("TOOL_SESSION_MAX_PARKED", 256),
		IgnoreClientTools:    os.Getenv("IGNORE_CLIENT_TOOLS") == "true",
	}
}

// ApplyFlags overrides configuration with CLI flag values (if non-empty).
func (c *Config) ApplyFlags(flagHost, flagPort, flagMode, flagDefaultModel string) {
	if flagHost != "" {
		c.Host = flagHost
	}
	if flagDefaultModel != "" {
		c.DefaultModel = flagDefaultModel
	}
	if flagPort != "" {
		c.Port = flagPort
	}
	if flagMode != "" {
		c.Mode = strings.ToLower(flagMode)
	}
}

// ListenAddr returns the host:port the HTTP server binds to.
func (c *Config) ListenAddr() string {
	return net.JoinHostPort(c.Host, c.Port)
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// envDurationOrDefault parses a Go duration string (e.g. "10m", "30s") from the
// environment, falling back to the default on absence or parse error.
func envDurationOrDefault(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}

// envIntOrDefault parses a positive integer from the environment, falling back
// to the default on absence, parse error, or non-positive value.
func envIntOrDefault(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}
