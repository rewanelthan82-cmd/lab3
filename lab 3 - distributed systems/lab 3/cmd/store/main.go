package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"haystack-fs/internal/haystack"
	"haystack-fs/internal/store"
)

func main() {
	cfg := store.LoadConfig()

	vm, err := haystack.NewVolumeManager(cfg.DataDir, cfg.DefaultVolumeIDs)
	if err != nil {
		log.Fatalf("[FATAL] failed to initialize VolumeManager: %v", err)
	}
	defer vm.CloseAll()

	cache := store.NewPhotoCache(cfg)
	defer cache.Close()

	srv := store.NewServer(cfg, vm, cache)
	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("[INFO] Haystack Store Service '%s' listening on %s (dataDir=%s, redis=%s)",
			cfg.NodeName, cfg.ListenAddr, cfg.DataDir, cfg.RedisAddr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[FATAL] store HTTP server error: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	log.Println("[INFO] Shutting down Haystack Store Service...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
}
