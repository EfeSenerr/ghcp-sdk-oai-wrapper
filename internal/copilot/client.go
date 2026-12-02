package copilot

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	copilot "github.com/github/copilot-sdk/go"
	"github.com/github/copilot-sdk/go/rpc"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/metrics"
)

// builtinMCPServers are the MCP servers the runtime supplies itself. MCP
// discovery does not report them, and the CLI's --disable-builtin-mcps flag
// does not apply in SDK server mode, so they are disabled per session by name.
var builtinMCPServers = []string{"github-mcp-server", "githubiq"}

// releaseTimeout bounds the background teardown of a finished session.
const releaseTimeout = 30 * time.Second

// Client wraps the Copilot SDK client with lifecycle management.
type Client struct {
	inner  *copilot.Client
	mu     sync.Mutex
	logger *slog.Logger
	// workDir is an empty, server-owned directory used as the working
	// directory of the CLI runtime and every session, so the runtime never
	// scans the server's own working directory (repo files, git state,
	// instruction files) when building a session.
	workDir  string
	releases sync.WaitGroup
	// disabledMCP lists every MCP server the runtime would otherwise start for
	// each session (user config, plugins, built-ins). Chat sessions never
	// expose MCP tools, so starting them only delays the first model call.
	disabledMCP []string
	// defaultModel is used for requests that do not name a model.
	defaultModel string
	health       healthCache
}

// NewClient creates a new Copilot SDK client wrapper.
// defaultModel is used for requests without a model and for the startup
// warm-up; it may be empty.
func NewClient(cliPath, githubToken, defaultModel string, logger *slog.Logger) *Client {
	if cliPath == "" {
		// The SDK defaults to an embedded runtime, which this server does not bundle.
		cliPath = "copilot"
	}

	workDir, err := os.MkdirTemp("", "ghcp-sdk-oai-wrapper-")
	if err != nil {
		logger.Warn("failed to create isolated working directory; using process working directory", "error", err)
		workDir = ""
	}
	if workDir != "" && strings.ContainsRune(cliPath, filepath.Separator) {
		// A relative CLI path would otherwise resolve against the new working directory.
		if abs, err := filepath.Abs(cliPath); err == nil {
			cliPath = abs
		}
	}

	opts := &copilot.ClientOptions{
		LogLevel:         "error",
		Connection:       copilot.StdioConnection{Path: cliPath},
		WorkingDirectory: workDir,
	}
	if githubToken != "" {
		opts.GitHubToken = githubToken
	}

	return &Client{
		inner:        copilot.NewClient(opts),
		logger:       logger,
		workDir:      workDir,
		disabledMCP:  append([]string(nil), builtinMCPServers...),
		defaultModel: defaultModel,
	}
}

// Start starts the underlying Copilot CLI server.
func (c *Client) Start(ctx context.Context) error {
	c.logger.Info("starting Copilot CLI server")
	if err := c.inner.Start(ctx); err != nil {
		return fmt.Errorf("copilot client start: %w", err)
	}
	c.logger.Info("Copilot CLI server started")
	c.discoverMCPServers(ctx)
	c.warmUp(ctx)
	c.loadModelCatalog(ctx)
	return nil
}

// loadModelCatalog lists models once at startup so metrics label and
// pre-initialise every known model before the first request. Failure is
// non-fatal: metrics fall back to prefix-based labels until a later listing
// (e.g. GET /v1/models) succeeds.
func (c *Client) loadModelCatalog(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := c.ListModels(ctx); err != nil {
		c.logger.Warn("model catalog unavailable at startup; metrics use prefix-based model labels", "error", err)
	}
}

// warmUp creates and releases one throwaway session for an available model so
// the runtime's one-time model initialisation (roughly a second) is not paid
// by the first client request. No prompt is sent, so it consumes no model
// usage. Failure is non-fatal.
func (c *Client) warmUp(ctx context.Context) {
	start := time.Now()
	model := c.defaultModel
	if model == "" {
		models, err := c.ListModels(ctx)
		if err != nil || len(models) == 0 {
			c.logger.Warn("session warm-up skipped: no models available", "error", err)
			return
		}
		model = models[0].ID
	}
	session, err := c.NewChatSession(ctx, model, "", false)
	if err != nil {
		c.logger.Warn("session warm-up failed", "error", err)
		return
	}
	c.ReleaseSession(session)
	c.logger.Info("session warm-up complete", "elapsed", time.Since(start).String())
}

// discoverMCPServers records the names of all MCP servers the runtime knows
// about so sessions can disable them. Failure is non-fatal: sessions then
// start with the runtime's default MCP servers.
func (c *Client) discoverMCPServers(ctx context.Context) {
	if c.inner.RPC == nil || c.inner.RPC.MCP == nil {
		return
	}
	req := &rpc.MCPDiscoverRequest{}
	if c.workDir != "" {
		req.WorkingDirectory = &c.workDir
	}
	res, err := c.inner.RPC.MCP.Discover(ctx, req)
	if err != nil {
		c.logger.Warn("failed to discover MCP servers; sessions will start them", "error", err)
		return
	}
	names := make([]string, 0, len(res.Servers))
	for _, s := range res.Servers {
		names = append(names, s.Name)
	}
	c.disabledMCP = append(c.disabledMCP, names...)
	c.logger.Info("disabling MCP servers for chat sessions", "servers", c.disabledMCP)
}

// Stop waits for in-flight session releases, then stops the underlying
// Copilot CLI server and removes the isolated working directory.
func (c *Client) Stop() {
	c.logger.Info("stopping Copilot CLI server")
	c.releases.Wait()
	_ = c.inner.Stop()
	if c.workDir != "" {
		_ = os.RemoveAll(c.workDir)
	}
}

// ReleaseSession tears down a finished one-shot session in the background:
// it disconnects the session and permanently deletes its persisted state.
// Disconnect alone keeps the session on disk for later resumption, which a
// stateless server never does, so every request would otherwise leave a
// session directory behind. Running in the background keeps the teardown
// RPCs off the response path.
func (c *Client) ReleaseSession(session *copilot.Session) {
	if session == nil {
		return
	}
	c.releases.Add(1)
	go func() {
		defer c.releases.Done()
		id := session.SessionID
		if err := session.Disconnect(); err != nil {
			c.logger.Debug("failed to disconnect session", "session_id", id, "error", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
		defer cancel()
		if err := c.inner.DeleteSession(ctx, id); err != nil {
			c.logger.Debug("failed to delete session", "session_id", id, "error", err)
		}
	}()
}

// ResolveModel returns model, or the configured default model when model is
// empty. The result is empty only when neither is set.
func (c *Client) ResolveModel(model string) string {
	if model != "" || c == nil {
		return model
	}
	return c.defaultModel
}

// ListModels returns the available models from the Copilot CLI. Every
// successful listing also refreshes the model labels used by metrics.
func (c *Client) ListModels(ctx context.Context) ([]copilot.ModelInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	models, err := c.inner.ListModels(ctx)
	if err == nil {
		ids := make([]string, 0, len(models))
		for _, m := range models {
			ids = append(ids, m.ID)
		}
		metrics.SetKnownModels(ids)
		c.setModelCount(len(ids))
	}
	return models, err
}

// CreateSession creates a new Copilot session with the given configuration.
func (c *Client) CreateSession(ctx context.Context, cfg *copilot.SessionConfig) (*copilot.Session, error) {
	return c.inner.CreateSession(ctx, cfg)
}

// NewChatSession creates a new Copilot chat session with common defaults.
// This is a convenience method that both OpenAI and Ollama handlers can use
// without depending on each other's types.
func (c *Client) NewChatSession(ctx context.Context, model, systemMessage string, streaming bool) (*copilot.Session, error) {
	return c.NewChatSessionWithTools(ctx, model, systemMessage, streaming, nil, "", "")
}

// NewChatSessionWithTools is like NewChatSession but also exposes caller-defined
// tools to the model. When tools is non-empty, only those tools are made
// available (built-in agentic tools stay disabled); when it is empty the
// session runs in agentic mode with the CLI's built-in tools (see
// chatSessionConfig). Empty reasoningEffort / contextTier fall back to the
// model-aware defaults applied by applyModelDefaults.
func (c *Client) NewChatSessionWithTools(ctx context.Context, model, systemMessage string, streaming bool, tools []copilot.Tool, reasoningEffort, contextTier string) (*copilot.Session, error) {
	cfg := c.chatSessionConfig(model, systemMessage, streaming, tools, reasoningEffort)
	c.applyModelDefaults(ctx, cfg, contextTier)
	if c.logger != nil {
		c.logger.Debug("creating chat session", "model", cfg.Model, "reasoning_effort", cfg.ReasoningEffort,
			"context_tier", string(cfg.ContextTier), "caller_tools", len(tools))
	}
	return c.inner.CreateSession(ctx, cfg)
}

// Session defaults applied when a request does not choose its own values.
// Open WebUI does not forward reasoning_effort / context_tier unless the user
// sets them explicitly, so without defaults sessions ran on model defaults.
const (
	DefaultReasoningEffort = "high"
	DefaultContextTier     = string(copilot.ContextTierLongContext)
)

// IsAutoModel reports whether model is Copilot's automatic model router, which
// rejects both reasoning effort and context tier at session creation
// ("Reasoning effort is not supported when using the \"auto\" model.").
func IsAutoModel(model string) bool {
	return strings.EqualFold(strings.TrimSpace(model), "auto")
}

// applyModelDefaults fills in the reasoning effort and context tier defaults
// using the (SDK-cached) model catalog, so a value is only ever sent to a model
// that advertises support for it. Explicit reasoning efforts were already
// validated by the HTTP handler and are kept as-is. The "auto" model never
// receives either knob.
func (c *Client) applyModelDefaults(ctx context.Context, cfg *copilot.SessionConfig, contextTier string) {
	if IsAutoModel(cfg.Model) {
		cfg.ReasoningEffort = ""
		cfg.ContextTier = ""
		return
	}
	info, ok := c.lookupModel(ctx, cfg.Model)
	if cfg.ReasoningEffort == "" && ok && info.Capabilities.Supports.ReasoningEffort &&
		slices.Contains(info.SupportedReasoningEfforts, DefaultReasoningEffort) {
		cfg.ReasoningEffort = DefaultReasoningEffort
	}
	if contextTier == "" {
		contextTier = DefaultContextTier
	}
	// Only models with a long-context price tier accept a tier selection;
	// single-tier models keep their only (default) window.
	if ok && modelHasLongContextTier(info) {
		cfg.ContextTier = copilot.ContextTier(contextTier)
	}
}

func (c *Client) lookupModel(ctx context.Context, model string) (copilot.ModelInfo, bool) {
	if c == nil || c.inner == nil || model == "" {
		return copilot.ModelInfo{}, false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	models, err := c.ListModels(lookupCtx)
	if err != nil {
		c.logger.Warn("model catalog unavailable; session defaults not applied", "model", model, "error", err)
		return copilot.ModelInfo{}, false
	}
	for _, m := range models {
		if m.ID == model {
			return m, true
		}
	}
	return copilot.ModelInfo{}, false
}

func modelHasLongContextTier(info copilot.ModelInfo) bool {
	return info.Billing != nil && info.Billing.TokenPrices != nil && info.Billing.TokenPrices.LongContext != nil
}

func (c *Client) chatSessionConfig(model, systemMessage string, streaming bool, tools []copilot.Tool, reasoningEffort string) *copilot.SessionConfig {
	cfg := &copilot.SessionConfig{
		Model:               model,
		ReasoningEffort:     reasoningEffort,
		Streaming:           copilot.Bool(streaming),
		OnPermissionRequest: copilot.PermissionHandler.ApproveAll,
		InfiniteSessions:    &copilot.InfiniteSessionConfig{Enabled: copilot.Bool(false)},
		// AvailableTools is left nil (all built-in CLI tools: shell, file ops,
		// web fetch, sub-agents) unless the caller supplies its own tools below.
		// NOTE: this enables server-side shell execution inside the container.
		WorkingDirectory: c.workDir,
		// Forward sub-agent events (tagged with AgentID) so the streaming
		// handler can group each sub-agent's output into its own dropdown.
		IncludeSubAgentStreamingEvents: copilot.Bool(true),

		// One-shot chat sessions need none of the CLI's agentic context. These
		// mirror the SDK's ModeEmpty defaults (which we cannot use because it
		// relocates COPILOT_HOME and thereby the CLI's stored login) and cut
		// session-creation work and prompt size.
		EnableConfigDiscovery:              copilot.Bool(false),
		SkipCustomInstructions:             copilot.Bool(true),
		EnableOnDemandInstructionDiscovery: copilot.Bool(false),
		EnableFileHooks:                    copilot.Bool(false),
		EnableHostGitOperations:            copilot.Bool(false),
		EnableSessionStore:                 copilot.Bool(false),
		EnableSkills:                       copilot.Bool(false),
		EnableExperimentalMode:             copilot.Bool(false),
		EnableSessionTelemetry:             copilot.Bool(false),
		SkipEmbeddingRetrieval:             copilot.Bool(true),
		EmbeddingCacheStorage:              copilot.String("in-memory"),
		CustomAgentsLocalOnly:              copilot.Bool(true),
		Memory:                             &copilot.MemoryConfiguration{Enabled: false},
		MCPOAuthTokenStorage:               "in-memory",
		DisabledMCPServers:                 c.disabledMCP,
	}
	if len(tools) > 0 {
		names := make([]string, 0, len(tools))
		for _, t := range tools {
			names = append(names, t.Name)
		}
		cfg.Tools = tools
		cfg.AvailableTools = names
	}
	if len(tools) == 0 {
		// Agentic mode: "append" keeps Copilot's managed persona and built-in
		// tool instructions (which "replace" discards, hurting tool use) and
		// adds our base instruction plus any caller system message.
		content := baseSystemInstruction
		if systemMessage != "" {
			content += "\n\n" + systemMessage
		}
		cfg.SystemMessage = &copilot.SystemMessageConfig{
			Mode:    "append",
			Content: content,
		}
	} else if systemMessage != "" {
		cfg.SystemMessage = &copilot.SystemMessageConfig{
			Mode:    "replace",
			Content: systemMessage,
		}
	} else {
		// Keep the default prompt but drop the host environment section
		// (cwd, OS, git state), which is meaningless to API callers.
		cfg.SystemMessage = &copilot.SystemMessageConfig{
			Mode: "customize",
			Sections: map[string]copilot.SectionOverride{
				"environment_context": {Action: copilot.SectionActionRemove},
			},
		}
	}
	return cfg
}

// baseSystemInstruction is appended to every agentic session. It steers the
// agent to finish multi-step work within a single response instead of
// dispatching background sub-agents and ending the turn to "wait" for them —
// in this non-interactive bridge the model never gets another turn, so that
// pattern leaves the request without a final synthesis.
const baseSystemInstruction = "You are answering through a single-response API; there is no interactive " +
	"follow-up turn. Complete the entire task within this one response. If the task " +
	"needs research or multiple steps, do that work inline now (using your tools and " +
	"sub-agents) and wait for each sub-agent's results before continuing. Do NOT " +
	"dispatch background or fire-and-forget agents and then end your turn saying you " +
	"will wait for results — you will not get another turn. Always produce the full, " +
	"synthesized final answer before you finish."

// UpdateSessionTools replaces caller-provided tools and their allowlist before
// a parked agent loop resumes. Runtime built-in and MCP tools remain disabled.
func UpdateSessionTools(ctx context.Context, session *copilot.Session, tools []copilot.Tool) error {
	if session == nil {
		return fmt.Errorf("update session tools: nil session")
	}
	if session.RPC == nil || session.RPC.Options == nil {
		return fmt.Errorf("update session tools: session RPC unavailable")
	}
	if err := session.SetTools(ctx, tools); err != nil {
		return fmt.Errorf("update session tools: %w", err)
	}
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	result, err := session.RPC.Options.Update(ctx, &rpc.SessionUpdateOptionsParams{AvailableTools: names})
	if err != nil {
		return fmt.Errorf("update session tool allowlist: %w", err)
	}
	if !result.Success {
		return fmt.Errorf("update session tool allowlist: runtime rejected update")
	}
	return nil
}

// ResolvePendingTool delivers a result for a pending external tool call on a
// live session. A declaration-only tool (nil handler) leaves the model's call
// pending — surfaced as a *copilot.ExternalToolRequestedData carrying a
// RequestID — instead of running a handler. Calling this resolves that exact
// pending call from outside any handler, letting the original agent loop
// continue to its final answer. This is the mechanism behind faithful OpenAI
// tool round-trips ("session parking"): the turn-1 session is kept alive and its
// pending call is resolved on turn-2 with the client-supplied result.
//
// requestID comes from the ExternalToolRequestedData event captured on turn-1.
func ResolvePendingTool(ctx context.Context, session *copilot.Session, requestID, result string) error {
	if session == nil {
		return fmt.Errorf("resolve pending tool: nil session")
	}
	if session.RPC == nil || session.RPC.Tools == nil {
		return fmt.Errorf("resolve pending tool: session RPC unavailable")
	}
	_, err := session.RPC.Tools.HandlePendingToolCall(ctx, &rpc.HandlePendingToolCallRequest{
		RequestID: requestID,
		Result:    rpc.ExternalToolStringResult(result),
	})
	if err != nil {
		return fmt.Errorf("resolve pending tool %s: %w", requestID, err)
	}
	return nil
}
