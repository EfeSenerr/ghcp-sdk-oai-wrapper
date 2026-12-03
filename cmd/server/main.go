package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/admin"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/config"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/handler"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/metrics"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/middleware"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/observe"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/ollama"
)

// version is set at build time via ldflags:
//
//	go build -ldflags "-X main.version=1.2.3"
var version = "dev"

func main() {
	// Captured first: the parent may already be gone once startup finishes.
	parentPID := os.Getppid()
	// Handle --version and --healthcheck before flag parsing (exit immediately).
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println(version)
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "--healthcheck" {
		cfg := config.Load()
		if !probeHealth(healthURL(cfg.Host, cfg.Port, cfg.Mode), 3*time.Second) {
			os.Exit(1)
		}
		os.Exit(0)
	}

	// Parse CLI flags.
	var flagHost, flagPort, flagMode, flagDefaultModel string
	flag.StringVar(&flagHost, "host", "", "HTTP listen host; empty binds all interfaces (overrides HOST env var)")
	flag.StringVar(&flagPort, "port", "", "HTTP listen port (overrides PORT env var)")
	flag.StringVar(&flagMode, "mode", "", "API mode: openai or ollama (overrides MODE env var)")
	flag.StringVar(&flagDefaultModel, "default-model", "", "Model used when a request omits one (overrides DEFAULT_MODEL env var)")
	flag.Parse()

	cfg := config.Load()
	cfg.ApplyFlags(flagHost, flagPort, flagMode, flagDefaultModel)

	logLevel := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
	logger.Info("ghcp-sdk-oai-wrapper", "version", version)
	startedAt := time.Now()

	adminEnabled := cfg.AdminAddr != "" || cfg.AdminToken != ""
	if adminEnabled {
		if cfg.AdminAddr == "" || cfg.AdminToken == "" {
			logger.Error("ADMIN_ADDR and ADMIN_TOKEN must be set together")
			os.Exit(1)
		}
		if err := admin.ValidateAddr(cfg.AdminAddr); err != nil {
			logger.Error("invalid admin address", "error", err)
			os.Exit(1)
		}
	}

	// Bind listeners before starting the Copilot runtime so a busy port fails
	// fast, with a dedicated exit code supervisors can surface.
	listener := listenOrExit(cfg.ListenAddr(), logger)
	var adminListener net.Listener
	if adminEnabled {
		adminListener = listenOrExit(cfg.AdminAddr, logger)
	}

	// Initialize Copilot SDK client
	client := copilot.NewClient(cfg.CopilotCLIPath, cfg.GitHubToken, cfg.DefaultModel, logger)
	if err := client.Start(context.Background()); err != nil {
		logger.Error("failed to start Copilot client", "error", err)
		os.Exit(1)
	}
	defer client.Stop()

	// Build router with mode-based route registration
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())

	var authExempt []string
	var toolRegistry *handler.ToolSessionRegistry
	switch cfg.Mode {
	case "ollama":
		mux.HandleFunc("/", ollama.Root(version))
		mux.HandleFunc("/api/chat", ollama.Chat(client, logger))
		mux.HandleFunc("/api/generate", ollama.Generate(client, logger))
		mux.HandleFunc("/api/tags", ollama.Tags(client, logger))
		mux.HandleFunc("/api/show", ollama.Show(client, logger))
		mux.HandleFunc("/api/version", ollama.Version(version))
		authExempt = []string{"/", "/api/version", "/metrics"}
	default: // "openai"
		toolRegistry = handler.NewToolSessionRegistry(cfg.ToolSessionTTL, cfg.ToolSessionMaxParked, client.ReleaseSession, logger)
		toolRegistry.StartGC(context.Background())
		mux.HandleFunc("/healthz", handler.Health())
		mux.HandleFunc("/v1/chat/completions", handler.ChatCompletions(client, toolRegistry, logger, handler.WithIgnoreClientTools(cfg.IgnoreClientTools)))
		mux.HandleFunc("/v1/models", handler.Models(client, logger))
		authExempt = []string{"/healthz", "/metrics"}
	}

	// Apply middleware: metrics first (all requests), then activity tracking
	// (so rejected requests are visible too), then auth (skips exempt paths).
	recorder := observe.NewRecorder(0)
	trackRequests := observe.Middleware(recorder, map[string]string{
		"/v1/chat/completions": "openai",
		"/api/chat":            "ollama",
		"/api/generate":        "ollama",
	})
	authMiddleware := middleware.Auth(cfg.APIKey, authExempt...)
	srv := &http.Server{
		Handler: metrics.Middleware(trackRequests(authMiddleware(mux))),
		// No WriteTimeout: it is an absolute deadline for the whole response
		// that writes and SSE heartbeats never extend, so it would cut long
		// agentic streams mid-body (clients then see a truncated chunked
		// response). Streams are bounded per request instead. ReadTimeout is
		// also unset so large base64 attachments are not capped (body size is
		// limited by http.MaxBytesReader); ReadHeaderTimeout guards against
		// slow-header clients.
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Start server
	go func() {
		logger.Info("server starting", "addr", listener.Addr().String(), "mode", cfg.Mode, "auth_enabled", cfg.APIKey != "")
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			logger.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	var adminSrv *http.Server
	if adminEnabled {
		healthCtx, stopHealth := context.WithCancel(context.Background())
		defer stopHealth()
		client.StartHealthMonitor(healthCtx, time.Minute)
		adminSrv = &http.Server{
			Handler: admin.Handler(cfg.AdminToken, admin.Deps{
				Version: version, Mode: cfg.Mode, ListenAddr: listener.Addr().String(), StartedAt: startedAt,
				Recorder: recorder, Health: client.Health, ParkedSessions: toolRegistry.Len, Logger: logger,
			}),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		go func() {
			logger.Info("admin API starting", "addr", adminListener.Addr().String())
			if err := adminSrv.Serve(adminListener); err != nil && err != http.ErrServerClosed {
				logger.Error("admin server error", "error", err)
			}
		}()
	}

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	if cfg.ExitWithParent {
		go watchParent(parentPID, quit, logger)
	}
	sig := <-quit
	logger.Info("shutting down", "signal", sig.String())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if adminSrv != nil {
		// Event streams never end on their own; close rather than drain.
		_ = adminSrv.Close()
	}
	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("server shutdown error", "error", err)
	}
	if toolRegistry != nil {
		toolRegistry.Close()
	}

	logger.Info("server stopped")
}

// exitPortInUse is the exit code used when a listen address is already taken.
const exitPortInUse = 3

func listenOrExit(addr string, logger *slog.Logger) net.Listener {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			logger.Error("address already in use", "addr", addr)
			os.Exit(exitPortInUse)
		}
		logger.Error("failed to listen", "addr", addr, "error", err)
		os.Exit(1)
	}
	return ln
}

// watchParent requests shutdown once the original parent process is gone
// (the process is then re-parented, changing its parent PID).
func watchParent(ppid int, quit chan<- os.Signal, logger *slog.Logger) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		// Re-parenting to launchd (PID 1) also means the supervisor is gone.
		if current := os.Getppid(); current != ppid || current == 1 {
			logger.Warn("parent process exited; shutting down", "parent_pid", ppid)
			quit <- syscall.SIGTERM
			return
		}
		<-ticker.C
	}
}
