package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/bi"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/config"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/httpapi"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/ml"
	"github.com/Alfa-future-hack-okoAI/Insight-Service/internal/store"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}

	db, err := store.Open(context.Background(), cfg.DatabaseURL, store.PoolConfig{
		MinConns: cfg.DBMinConns,
		MaxConns: cfg.DBMaxConns,
		Timeout:  cfg.DBTimeout,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	handler := httpapi.NewWithStoreAndTokens(
		bi.NewClient(cfg.BIURL, cfg.HTTPTimeout, cfg.MaxJSONBytes),
		ml.NewClient(cfg.MLURL, cfg.MLTimeout, cfg.MaxJSONBytes),
		db,
		cfg.MaxJSONBytes,
		cfg.MaxHistoryBytes,
		cfg.DBTimeout,
		cfg.MLTimeout+cfg.DBTimeout+5*time.Second,
		cfg.DigestServiceToken,
		cfg.BIChatAccessToken,
	)

	server := &http.Server{
		Addr:              cfg.ListenAddress,
		Handler:           httpapi.WithRequestTimeout(cfg.MLTimeout, handler),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      cfg.MLTimeout + cfg.DBTimeout + 10*time.Second,
		IdleTimeout:       60 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	serverErrors := make(chan error, 1)
	go func() {
		serverErrors <- server.ListenAndServe()
	}()

	select {
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	case <-stop:
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			log.Fatal(err)
		}
	}
}
