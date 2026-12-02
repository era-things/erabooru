package main

import (
	"context"
	"errors"
	"log"
	"os/signal"
	"syscall"

	"era/booru/internal/config"
	"era/booru/internal/server"
)

func main() {
	log.Println("Loading config...")
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("error loading configuration: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv, err := server.New(ctx, cfg)
	if err != nil {
		log.Fatalf("init server: %v", err)
	}
	log.Printf("Starting Gin server on %s", cfg.ListenAddr)
	runErr := srv.Run(ctx, cfg.ListenAddr)
	if err := errors.Join(runErr, srv.Close()); err != nil {
		log.Fatalf("server: %v", err)
	}
}
