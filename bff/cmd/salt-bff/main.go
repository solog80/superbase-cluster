package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"salt-bff/internal/config"
	"salt-bff/internal/handlers"
	"salt-bff/internal/httpclient"
)

func main() {
	cfg := config.FromEnv()
	client := httpclient.New()
	bff := handlers.NewServer(cfg, client)

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           bff.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	bgCtx, cancelBG := context.WithCancel(context.Background())
	defer cancelBG()

	warmCtx, cancelWarm := context.WithTimeout(bgCtx, 15*time.Second)
	bff.WarmCaches(warmCtx)
	bff.StartBackgroundWorkers(bgCtx)

	errCh := make(chan error, 1)
	go func() {
		log.Printf("SaltMedia Go BFF (salt-bff) listening on :%s", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		cancelWarm()
		cancelBG()
		log.Fatalf("server failed: %v", err)
	case sig := <-sigCh:
		log.Printf("received %s, shutting down gracefully...", sig)
		cancelWarm()
		cancelBG()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("graceful shutdown error: %v", err)
		}
	}
}
