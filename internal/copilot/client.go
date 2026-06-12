package copilot

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	copilot "github.com/github/copilot-sdk/go"
)

// Client wraps the Copilot SDK client with lifecycle management.
type Client struct {
	inner  *copilot.Client
	mu     sync.Mutex
	logger *slog.Logger
}

// NewClient creates a new Copilot SDK client wrapper.
func NewClient(cliPath string, githubToken string, logger *slog.Logger) *Client {
	opts := &copilot.ClientOptions{
		LogLevel: "error",
	}
	if cliPath != "" {
		opts.Connection = copilot.StdioConnection{Path: cliPath}
	}
	if githubToken != "" {
		opts.GitHubToken = githubToken
	}

	return &Client{
		inner:  copilot.NewClient(opts),
		logger: logger,
	}
}

// Start starts the underlying Copilot CLI server.
func (c *Client) Start(ctx context.Context) error {
	c.logger.Info("starting Copilot CLI server")
	if err := c.inner.Start(ctx); err != nil {
		return fmt.Errorf("copilot client start: %w", err)
	}
	c.logger.Info("Copilot CLI server started")
	return nil
}

// Stop stops the underlying Copilot CLI server.
func (c *Client) Stop() {
	c.logger.Info("stopping Copilot CLI server")
	_ = c.inner.Stop()
}

// ListModels returns the available models from the Copilot CLI.
func (c *Client) ListModels(ctx context.Context) ([]copilot.ModelInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inner.ListModels(ctx)
}

// CreateSession creates a new Copilot session with the given configuration.
func (c *Client) CreateSession(ctx context.Context, cfg *copilot.SessionConfig) (*copilot.Session, error) {
	return c.inner.CreateSession(ctx, cfg)
}

// ChatOptions carries optional per-request session settings forwarded from the
// OpenAI-compatible request body (e.g. reasoning_effort, context_tier). Empty
// fields fall back to the session defaults set in NewChatSession.
type ChatOptions struct {
	// ReasoningEffort: "low" | "medium" | "high" | "xhigh". Empty = use the
	// session default set in NewChatSession ("high").
	ReasoningEffort string
	// ContextTier: "default" | "long_context". Empty = use the session default
	// set in NewChatSession ("long_context").
	ContextTier string
}

// NewChatSession creates a new Copilot chat session with common defaults.
// This is a convenience method that both OpenAI and Ollama handlers can use
// without depending on each other's types. Optional per-request overrides
// (reasoning effort, context tier) may be supplied via opts.
func (c *Client) NewChatSession(ctx context.Context, model, systemMessage string, streaming bool, opts ...ChatOptions) (*copilot.Session, error) {
	cfg := &copilot.SessionConfig{
		Model:               model,
		Streaming:           copilot.Bool(streaming),
		OnPermissionRequest: copilot.PermissionHandler.ApproveAll,
		InfiniteSessions:    &copilot.InfiniteSessionConfig{Enabled: copilot.Bool(false)},
		// Forward sub-agent streaming deltas (default true). The OpenAI streaming
		// handler buffers each sub-agent's tokens into its own ordered block keyed
		// by agentId, so parallel sub-agents are shown grouped (not interleaved
		// token-by-token). Setting this false would hide sub-agent output entirely.
		IncludeSubAgentStreamingEvents: copilot.Bool(true),
		// Default every session to maximum reasoning + long context. Open WebUI
		// does not forward reasoning_effort/context_tier in the request body, so
		// relying on per-request overrides alone left sessions on the model
		// default. These remain overridable below when a request does supply
		// explicit values.
		ReasoningEffort: "high",
		ContextTier:     copilot.ContextTier("long_context"),
		// AvailableTools left UNSET so the client's default mode exposes all
		// built-in CLI tools (shell, file ops, URL fetch) for an agentic
		// tool-use loop. (Setting it to []string{} disables all tools.)
		// NOTE: this enables server-side shell execution inside the container.
	}
	if len(opts) > 0 {
		if opts[0].ReasoningEffort != "" {
			cfg.ReasoningEffort = opts[0].ReasoningEffort
		}
		if opts[0].ContextTier != "" {
			cfg.ContextTier = copilot.ContextTier(opts[0].ContextTier)
		}
	}
	// Always append a base instruction (plus any caller/OWUI system message).
	// "append" keeps Copilot's managed persona + tool instructions, then adds
	// our content (was "replace", which discarded the CLI's tool-use guidance).
	content := baseSystemInstruction
	if systemMessage != "" {
		content = content + "\n\n" + systemMessage
	}
	cfg.SystemMessage = &copilot.SystemMessageConfig{
		Mode:    "append",
		Content: content,
	}
	return c.inner.CreateSession(ctx, cfg)
}

// baseSystemInstruction is appended to every session. It steers the agent to
// finish multi-step work within a single response instead of dispatching
// background/fire-and-forget sub-agents and ending the turn to "wait" for them
// — a pattern that, in this non-interactive bridge, leaves the request with no
// final synthesis (the model never gets re-invoked to continue).
const baseSystemInstruction = "You are answering through a single-response API; there is no interactive " +
	"follow-up turn. Complete the entire task within this one response. If the task " +
	"needs research or multiple steps, do that work inline now (using your tools and " +
	"sub-agents) and wait for each sub-agent's results before continuing. Do NOT " +
	"dispatch background or fire-and-forget agents and then end your turn saying you " +
	"will wait for results — you will not get another turn. Always produce the full, " +
	"synthesized final answer before you finish."
