package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"chatgpt2api/internal/app"
	"chatgpt2api/internal/config"
	"chatgpt2api/internal/database"
)

func main() {
	var (
		envFile     string
		webDir      string
		showVersion bool
	)
	flag.StringVar(&envFile, "env-file", "", "Path to .env configuration file")
	flag.StringVar(&envFile, "e", "", "Path to .env configuration file (shorthand)")
	flag.StringVar(&webDir, "web-dir", "", "Override embedded web UI static directory")
	flag.BoolVar(&showVersion, "version", false, "Print version and exit")
	flag.Parse()

	if showVersion {
		fmt.Printf("chatgpt2api v%s (commit=%s built=%s)\n", config.Version, config.GitCommit, config.BuildTime)
		return
	}

	cfg, err := config.Load(envFile, webDir)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	application, err := app.New(cfg)
	if err != nil {
		log.Fatalf("startup error: %v", err)
	}
	application.StartBackground()

	srv := &http.Server{
		Addr:              cfg.ListenAddr(),
		Handler:           application.Handler,
		ReadHeaderTimeout: 30 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("chatgpt2api v%s listening on http://%s (db=%s url=%s data=%s)",
			config.Version, cfg.ListenAddr(), application.DB.Dialect, database.DisplayURL(cfg.DatabaseURL), cfg.DataDir)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("received signal %s, shutting down gracefully...", sig)
	case err := <-errCh:
		log.Fatalf("server error: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	application.Shutdown()
	log.Printf("chatgpt2api stopped cleanly")
}
