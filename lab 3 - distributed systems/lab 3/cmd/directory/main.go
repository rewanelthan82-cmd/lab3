package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"haystack-fs/internal/directory"
)

func main() {
	cfg := directory.LoadConfig()

	// Retry MongoDB connection on startup while container boots
	var db *directory.DB
	var err error
	for attempt := 1; attempt <= 15; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		db, err = directory.ConnectDB(ctx, cfg)
		cancel()
		if err == nil {
			break
		}
		log.Printf("[WARN] MongoDB connect attempt %d/15 failed: %v", attempt, err)
		time.Sleep(1500 * time.Millisecond)
	}
	if err != nil {
		log.Fatalf("[FATAL] could not connect to MongoDB: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = db.Close(ctx)
	}()

	cache := directory.NewDirectoryCache(cfg)
	defer cache.Close()

	srv := directory.NewServer(cfg, db, cache)
	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("[INFO] Haystack Directory Service '%s' listening on %s (mongo=%s, redis=%s, store=%s)",
			cfg.NodeName, cfg.ListenAddr, cfg.MongoURI, cfg.RedisAddr, cfg.StoreURL)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[FATAL] directory HTTP server error: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	log.Println("[INFO] Shutting down Haystack Directory Service...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
}
