// Command cc-bridge is the single-binary Feishu ↔ Claude Code bridge.
// Launching the exe starts the HTTP server, loads/creates config, spins up
// the Claude manager, and opens the Web UI in the user's default browser.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/pkg/browser"
	"go.uber.org/zap"

	"github.com/cc-bridge/cc-bridge/internal/claude"
	"github.com/cc-bridge/cc-bridge/internal/config"
	"github.com/cc-bridge/cc-bridge/internal/events"
	"github.com/cc-bridge/cc-bridge/internal/feishu"
	"github.com/cc-bridge/cc-bridge/internal/logger"
	"github.com/cc-bridge/cc-bridge/internal/router"
	"github.com/cc-bridge/cc-bridge/internal/web"
)

var version = "v0.1.0"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	cfgPath := flag.String("config", defaultConfigPath(), "path to config.yaml")
	noBrowser := flag.Bool("no-browser", false, "do not open browser on start")
	flag.Parse()

	store, err := config.Open(*cfgPath)
	if err != nil {
		return fmt.Errorf("open config: %w", err)
	}
	cfg := store.Current()

	bus := events.New()

	log, err := logger.New(logger.Config{
		Level:      cfg.Logging.Level,
		Dir:        cfg.Logging.Dir,
		MaxSizeMB:  cfg.Logging.MaxSizeMB,
		MaxAgeDays: cfg.Logging.MaxAgeDays,
		MaxBackups: cfg.Logging.MaxBackups,
	}, bus)
	if err != nil {
		return fmt.Errorf("init logger: %w", err)
	}
	defer log.Sync()

	log.Info("cc-bridge starting",
		zap.String("version", version),
		zap.String("config", *cfgPath),
		zap.String("bind", cfg.Server.Bind),
		zap.Int("port", cfg.Server.Port),
	)

	claudeMgr := claude.New(cfg, bus, log)
	feishuClient := feishu.New(cfg.Feishu, log, bus)
	routerSvc := router.New(cfg, feishuClient, claudeMgr, log, bus)

	// Re-apply config whenever it changes.
	go func() {
		ch := store.Subscribe()
		for next := range ch {
			log.Info("config reloaded")
			claudeMgr.Apply(next)
			feishuClient.UpdateCreds(next.Feishu)
			routerSvc.Apply(next)
			bus.Publish("config_reloaded", map[string]any{"ts": time.Now()})
		}
	}()

	webServer, err := web.New(web.Deps{
		Store:   store,
		Claude:  claudeMgr,
		Feishu:  feishuClient,
		Router:  routerSvc,
		Bus:     bus,
		Logger:  log,
		Version: version,
		StartAt: time.Now(),
	})
	if err != nil {
		return fmt.Errorf("init web: %w", err)
	}

	addr := fmt.Sprintf("%s:%d", cfg.Server.Bind, cfg.Server.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           webServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		log.Info("http listening", zap.String("addr", addr))
		err := srv.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	if !*noBrowser && cfg.Server.AutoOpenBrowser {
		go openBrowser(fmt.Sprintf("http://%s:%d", browserHost(cfg.Server.Bind), cfg.Server.Port), log)
	}

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errCh:
		log.Error("http server error", zap.Error(err))
		return err
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = srv.Shutdown(shutdownCtx)
	bus.Close()
	return nil
}

func defaultConfigPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "config.yaml"
	}
	return filepath.Join(filepath.Dir(exe), "config.yaml")
}

// browserHost converts 0.0.0.0 / :: to something browsers can actually open.
func browserHost(bind string) string {
	switch bind {
	case "", "0.0.0.0", "::":
		return "127.0.0.1"
	default:
		return bind
	}
}

func openBrowser(url string, log *zap.Logger) {
	// Give the server a moment to bind.
	time.Sleep(300 * time.Millisecond)
	if err := browser.OpenURL(url); err != nil {
		log.Warn("failed to open browser", zap.Error(err), zap.String("url", url))
	}
}
