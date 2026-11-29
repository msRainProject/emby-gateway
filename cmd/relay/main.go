package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"golang.org/x/term"

	"relay/internal/auth"
	"relay/internal/config"
	"relay/internal/server"
	"relay/internal/storage"
	"relay/migrations"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "-v":
			fmt.Printf("relay %s\n", config.Version)
			return
		case "setup-admin":
			if err := runSetupAdmin(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "setup-admin error: %v\n", err)
				os.Exit(1)
			}
			return
		case "serve":
			if err := runServe(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "relay error: %v\n", err)
				os.Exit(1)
			}
			return
		}
	}

	if err := runServe(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "relay error: %v\n", err)
		os.Exit(1)
	}
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to Relay YAML configuration file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger := buildLogger(cfg.Logging)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	app, err := server.New(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := app.Close(); cerr != nil {
			logger.Error("failed closing app cleanly", "error", cerr)
		}
	}()

	if app.MasterKeyNew {
		logger.Warn("generated new external AES-256 master key — BACK UP THIS FILE SEPARATELY FROM SQLITE",
			"path", app.MasterKeySrc)
	}

	setupReq, err := app.Auth.SetupRequired(ctx)
	if err != nil {
		return fmt.Errorf("check setup state: %w", err)
	}
	if setupReq {
		fmt.Fprintln(os.Stderr, "=========================================================================")
		fmt.Fprintln(os.Stderr, "RELAY FIRST-RUN SETUP REQUIRED (No administrator account exists yet)")
		fmt.Fprintf(os.Stderr, "One-Time Setup Token: %s\n", app.Auth.SetupToken())
		fmt.Fprintf(os.Stderr, "Web Setup URL:        %s/admin/setup\n", cfg.Server.PublicURL)
		fmt.Fprintln(os.Stderr, "Or run CLI bootstrap: relay setup-admin -config <path> -username admin")
		fmt.Fprintln(os.Stderr, "=========================================================================")
	}

	app.StartBackground(ctx)

	// Streaming safety: WriteTimeout MUST remain 0 so multi-hour 4K video streams and SSE
	// connections are never killed by a global short HTTP write timeout.
	httpSrv := &http.Server{
		Addr:              cfg.Server.ListenAddr,
		Handler:           app.Router,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
		WriteTimeout:      0,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("Relay Emby Federation Gateway listening",
			"addr", cfg.Server.ListenAddr,
			"public_url", app.APIHandler.CurrentSettings().PublicURL,
			"server_id", app.ServerID,
			"version", config.Version,
		)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutdown signal received; draining active connections")
		shutCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		logger.Info("Relay stopped cleanly")
		return nil
	}
}

func runSetupAdmin(args []string) error {
	fs := flag.NewFlagSet("setup-admin", flag.ContinueOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to Relay YAML configuration file")
	username := fs.String("username", "", "administrator username")
	displayName := fs.String("display-name", "", "administrator display name")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	uname := strings.TrimSpace(*username)
	if uname == "" {
		fmt.Fprint(os.Stderr, "Admin username: ")
		reader := bufio.NewReader(os.Stdin)
		line, err := reader.ReadString('\n')
		if err != nil && len(line) == 0 {
			return fmt.Errorf("read username: %w", err)
		}
		uname = strings.TrimSpace(line)
	}

	password := os.Getenv("RELAY_ADMIN_PASSWORD")
	if password == "" {
		if term.IsTerminal(int(os.Stdin.Fd())) {
			fmt.Fprint(os.Stderr, "Admin password (min 10 chars): ")
			raw, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			if err != nil {
				return fmt.Errorf("read password: %w", err)
			}
			password = string(raw)
		} else {
			return errors.New("non-interactive mode requires RELAY_ADMIN_PASSWORD environment variable")
		}
	}

	ctx := context.Background()
	store, err := storage.Open(cfg.Storage.DBPath)
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	storeClosed := false
	defer func() {
		if !storeClosed {
			_ = store.Close()
		}
	}()

	if err := store.Migrate(ctx, migrations.FS); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}

	authSvc, err := auth.NewService(store, cfg.Security)
	if err != nil {
		return fmt.Errorf("init auth service: %w", err)
	}

	user, err := authSvc.CreateAdminCLI(ctx, uname, strings.TrimSpace(*displayName), password)
	if err != nil {
		return err
	}

	storeClosed = true
	if err := store.Close(); err != nil {
		return fmt.Errorf("close storage: %w", err)
	}

	fmt.Printf("Initial administrator created successfully: username=%s id=%s\n", user.Username, user.ID)
	return nil
}

func defaultConfigPath() string {
	if env := strings.TrimSpace(os.Getenv("RELAY_CONFIG")); env != "" {
		return env
	}
	if _, err := os.Stat("/etc/relay/relay.yaml"); err == nil {
		return "/etc/relay/relay.yaml"
	}
	return "configs/relay.example.yaml"
}

func buildLogger(cfg config.LoggingConfig) *slog.Logger {
	var level slog.Level
	switch strings.ToLower(strings.TrimSpace(cfg.Level)) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(strings.TrimSpace(cfg.Format), "json") {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}
