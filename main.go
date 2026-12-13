package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"charm.land/log/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"mcstatus-exporter/internal/config"
	"mcstatus-exporter/internal/ping"
	"mcstatus-exporter/internal/queue"
)

func main() {
	log.Info("mcstatus-exporter")

	cfgFile := config.GetEnv("CONFIG_FILE", "servers.yaml")
	store := config.NewStore()
	if err := store.Load(cfgFile); err != nil {
		log.Fatalf("error loading config: %v", err)
	}
	store.Watch(cfgFile)

	prometheus.MustRegister(ping.Gauge)

	// Serialized so concurrent scrapes can't interleave Gauge.Reset with another scrape's writes.
	var scrapeMu sync.Mutex
	metricsHandler := promhttp.Handler()
	http.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		scrapeMu.Lock()
		defer scrapeMu.Unlock()
		ping.ApplyToGauge(ping.QueryAll(store.Snapshot()))
		metricsHandler.ServeHTTP(w, r)
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if config.GetEnv("QUEUE_ENABLED", "false") == "true" {
		producer, err := buildProducer(store)
		if err != nil {
			log.Fatalf("queue producer: %v", err)
		}
		go producer.Run(ctx)
		log.Info("queue producer started", "interval", producer.Interval, "source", producer.Source)
	}

	httpBindAddr := config.GetEnv("BIND", ":8080")
	log.Infof("listening on %s", httpBindAddr)

	server := &http.Server{Addr: httpBindAddr}
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("error starting HTTP server", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Error("http shutdown error", "err", err)
	}
}

func buildProducer(store *config.Store) (*queue.Producer, error) {
	var missing []string
	for _, key := range []string{"QUEUE_SOURCE", "CLOUDFLARE_API_TOKEN", "CLOUDFLARE_ACCOUNT_ID", "CLOUDFLARE_QUEUE_ID"} {
		if os.Getenv(key) == "" {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required env vars: %v", missing)
	}

	interval, err := time.ParseDuration(config.GetEnv("PING_INTERVAL", "30s"))
	if err != nil {
		return nil, fmt.Errorf("PING_INTERVAL: %w", err)
	}

	drainPerTick := 5
	if v := os.Getenv("SPOOL_DRAIN_PER_TICK"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("SPOOL_DRAIN_PER_TICK: must be positive integer")
		}
		drainPerTick = n
	}

	spool, err := queue.NewSpool(config.GetEnv("SPOOL_DIR", "./spool"))
	if err != nil {
		return nil, err
	}

	return &queue.Producer{
		Source:       os.Getenv("QUEUE_SOURCE"),
		Interval:     interval,
		DrainPerTick: drainPerTick,
		Store:        store,
		Client:       queue.NewClient(os.Getenv("CLOUDFLARE_ACCOUNT_ID"), os.Getenv("CLOUDFLARE_QUEUE_ID"), os.Getenv("CLOUDFLARE_API_TOKEN")),
		Spool:        spool,
	}, nil
}
