package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/waygate-ai/waygate/internal/budget"
	"github.com/waygate-ai/waygate/internal/cli"
	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/health"
	"github.com/waygate-ai/waygate/internal/mcp"
	"github.com/waygate-ai/waygate/internal/router"
	"github.com/waygate-ai/waygate/internal/server"
	"github.com/waygate-ai/waygate/internal/state"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "serve":
		if err := runServe(os.Args[2:]); err != nil {
			log.Fatalf("waygate serve: %v", err)
		}
	case "client-config":
		if err := runClientConfig(os.Args[2:]); err != nil {
			log.Fatalf("waygate client-config: %v", err)
		}
	case "mcp":
		if err := cli.RunMCPCommand(os.Args[2:], os.Stdout); err != nil {
			log.Fatalf("waygate mcp: %v", err)
		}
	case "role":
		if err := cli.RunRoleCommand(os.Args[2:], os.Stdout); err != nil {
			log.Fatalf("waygate role: %v", err)
		}
	case "provider":
		if err := cli.RunProviderCommand(os.Args[2:], os.Stdout); err != nil {
			log.Fatalf("waygate provider: %v", err)
		}
	case "key":
		if err := cli.RunKeyCommand(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			log.Fatalf("waygate key: %v", err)
		}
	case "config":
		os.Exit(runConfig(os.Args[2:], os.Stdout, os.Stderr))
	case "tool-check":
		if err := cli.RunToolCheckCommand(os.Args[2:], os.Stdout); err != nil {
			log.Fatalf("waygate tool-check: %v", err)
		}
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `Waygate — Role-Based Model Router & Unified MCP Switchboard

Usage:
  waygate serve [flags]
  waygate client-config [flags]
  waygate mcp <list|add|remove|test> [flags]
  waygate role <list|set|remove> [flags]
  waygate provider <list|set|remove> [flags]
  waygate key <list|show|create|delete|grant|revoke|set|reset|hash> [flags]
  waygate config export [--config F] [--state-file F] [--out F] [--check] [--json]
  waygate tool-check [--contract F]

Flags (serve):
  --config string        Path to YAML config file (default: WAYGATE_CONFIG or "waygate.yaml")
  --listen string        Override listen address from config (e.g. "0.0.0.0:8900")
  --state-file string    Override persistent JSON state overlay path (default: WAYGATE_STATE_FILE)

Flags (client-config):
  --client string        Target client: claude|codex|antigravity|opencode|hermes|chezmoi
  --url string           Waygate base URL (default: WAYGATE_URL or "http://127.0.0.1:8900")
  --token string         Waygate virtual bearer key (default: "${WAYGATE_API_KEY}")
  --model string         Primary model role alias (default: "deep")
  --small-model string   Fast/small model role alias (default: "fast")

Flags (config export): writes waygate.yaml merged with the state file, secrets
as ${VAR} references. --check prints only the drift. Exit 0 = no drift (or
export written), 1 = drift found with --check, 2 = error.

Flags (mcp / role / provider / key):
  --url string           Live Waygate URL (default: WAYGATE_URL or "http://127.0.0.1:8900")
  --admin-token string   Admin token (default: WAYGATE_ADMIN_TOKEN)
  --json                 JSON output (key)`)
}

func runClientConfig(args []string) error {
	defaultURL := os.Getenv("WAYGATE_URL")
	if defaultURL == "" {
		defaultURL = "http://127.0.0.1:8900"
	}

	fs := flag.NewFlagSet("client-config", flag.ContinueOnError)
	client := fs.String("client", "", "Target client (claude|codex|antigravity|opencode|hermes|chezmoi)")
	baseURL := fs.String("url", defaultURL, "Waygate base URL")
	token := fs.String("token", "", "Waygate bearer token or env var placeholder")
	model := fs.String("model", "deep", "Primary model role alias")
	smallModel := fs.String("small-model", "fast", "Fast/small model role alias")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *client == "" {
		return errors.New("--client is required (claude|codex|antigravity|opencode|hermes|chezmoi)")
	}
	out, err := cli.GenerateClientConfig(cli.ClientConfigOptions{
		Client:     *client,
		BaseURL:    *baseURL,
		Token:      *token,
		Model:      *model,
		SmallModel: *smallModel,
	})
	if err != nil {
		return err
	}
	fmt.Print(out)
	return nil
}

// budgetLedgerStatusMessage describes the startup state of the durable budget
// ledger. A first-run missing ledger with configured scopes is reported as a
// warning because Open has just initialized an empty durable ledger and marker;
// a missing ledger after initialization fails Open/startup closed, and a corrupt
// ledger also fails Open rather than starting empty.
func budgetLedgerStatusMessage(path string, scopes int, l *budget.Ledger) string {
	if path == "" {
		return ""
	}
	entries := len(l.Entries("", "", 0))
	if !l.FileExisted() {
		if scopes > 0 {
			return fmt.Sprintf("warning: budget ledger %s not found (scopes=%d); initialized an empty ledger for first run — if this is not the first run, restore the ledger from backup before paid traffic",
				path, scopes)
		}
		return fmt.Sprintf("budget ledger: %s (scopes=%d, empty ledger initialized)", path, scopes)
	}
	return fmt.Sprintf("budget ledger: %s (scopes=%d, entries=%d)", path, scopes, entries)
}

func runServe(args []string) error {
	defaultConfig := os.Getenv("WAYGATE_CONFIG")
	if defaultConfig == "" {
		defaultConfig = "waygate.yaml"
	}

	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfig, "Path to Waygate YAML config file")
	listenOverride := fs.String("listen", "", "Override HTTP listen address")
	stateFileOverride := fs.String("state-file", "", "Override persistent state overlay file path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	seedCfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if fields, err := config.ReadableConfigWithPlainSecrets(*configPath); err != nil {
		log.Printf("warning: could not check %s for plain-text secrets: %v", *configPath, err)
	} else if len(fields) > 0 {
		log.Printf("warning: %s is readable by other users and holds plain-text secrets in %s; move them to the environment (.env) as ${VAR} references or make the file private",
			*configPath, strings.Join(fields, ", "))
	}
	if *listenOverride != "" {
		seedCfg.Server.Listen = *listenOverride
	}
	if *stateFileOverride != "" {
		seedCfg.Server.StateFile = *stateFileOverride
	}

	st, err := state.NewStore(seedCfg, seedCfg.Server.StateFile)
	if err != nil {
		return err
	}
	if fields := st.PlainSecretFields(); len(fields) > 0 {
		log.Printf("warning: state file holds plain-text secrets in %s; set %s to encrypt them at the next start, or replace them with ${VAR} references",
			strings.Join(fields, ", "), state.StateKeyEnv)
	}
	for _, msg := range st.UnreadableSecretFields() {
		log.Printf("error: state file secret not loaded, the field is empty: %s", msg)
	}
	cfg := st.EffectiveConfig()

	ledger, err := budget.Open(cfg.Budget.LedgerFile)
	if err != nil {
		return fmt.Errorf("budget ledger startup refused: %w", err)
	}
	if cfg.Budget.LedgerFile != "" {
		log.Print(budgetLedgerStatusMessage(cfg.Budget.LedgerFile, len(cfg.Budget.Scopes), ledger))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	r, err := router.New(ctx, cfg, router.WithBudgetLedger(ledger))
	if err != nil {
		return err
	}
	defer r.Shutdown()

	sb := mcp.NewSwitchboard(cfg.MCP)
	defer sb.Close()

	emitter := health.NewWebhookEmitter(cfg.Health.Webhooks)
	tracker := health.NewTracker(cfg.Health, emitter)
	for name, p := range cfg.Providers {
		tracker.Register("provider", name, p.HealthURL)
	}
	for ns, s := range cfg.MCP.Servers {
		if s.IsEnabled() {
			tracker.Register("mcp", ns, s.HealthURL)
		}
	}
	r.SetObserver(func(provider string, err error) {
		tracker.Record("provider", provider, err)
	})
	sb.SetObserver(func(ns string, err error) {
		tracker.Record("mcp", ns, err)
	})
	tracker.StartProbes(ctx)

	srv := server.New(r, server.WithSwitchboard(sb), server.WithHealthTracker(tracker), server.WithStateStore(st))
	// Every request context derives from requestCtx, so shutdown can cancel
	// in-flight model calls with router.ErrShuttingDown.
	requestCtx, cancelRequests := context.WithCancelCause(context.Background())
	defer cancelRequests(nil)
	httpServer := &http.Server{
		BaseContext:       func(net.Listener) context.Context { return requestCtx },
		Addr:              cfg.Server.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout, // 0 by default so long SSE streams are not hard-killed
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("waygate listening on %s (providers=%d roles=%d mcp_namespaces=%d)", cfg.Server.Listen, len(cfg.Providers), len(cfg.Roles), len(sb.Namespaces()))
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		log.Printf("shutting down waygate...")
		return gracefulShutdown(httpServer, cancelRequests, r, requestGrace, shutdownLimit)
	case err := <-errCh:
		return err
	}
}
