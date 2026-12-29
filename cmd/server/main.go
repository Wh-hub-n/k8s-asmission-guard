package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Wh-hub-n/k8s-admission-guard/internal/policy"
	"github.com/Wh-hub-n/k8s-admission-guard/internal/webhook"
)

func main() {
	addr := flag.String("addr", ":8443", "HTTPS listen address for admission webhooks")
	metricsAddr := flag.String("metrics-addr", ":9090", "HTTP listen address for /metrics and /healthz")
	tlsCert := flag.String("tls-cert", "/etc/webhook/certs/tls.crt", "path to TLS certificate")
	tlsKey := flag.String("tls-key", "/etc/webhook/certs/tls.key", "path to TLS private key")
	configPath := flag.String("config", "/etc/webhook/config/policy.json", "path to policy JSON config")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := policy.LoadConfig(*configPath)
	if err != nil {
		logger.Error("load policy config", "err", err)
		os.Exit(1)
	}

	metrics := webhook.NewMetrics()
	h := webhook.NewHandler(cfg, metrics, logger)

	webhookMux := http.NewServeMux()
	webhookMux.HandleFunc("/mutate", h.Mutate)
	webhookMux.HandleFunc("/validate", h.Validate)

	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", metrics.Handler())
	metricsMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})

	webhookServer := &http.Server{
		Addr:              *addr,
		Handler:           webhookMux,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
	metricsServer := &http.Server{
		Addr:              *metricsAddr,
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 2)
	go func() {
		logger.Info("starting webhook server", "addr", *addr)
		if err := webhookServer.ListenAndServeTLS(*tlsCert, *tlsKey); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	go func() {
		logger.Info("starting metrics server", "addr", *metricsAddr)
		if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		logger.Error("server failed", "err", err)
		os.Exit(1)
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := webhookServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("webhook shutdown", "err", err)
	}
	if err := metricsServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("metrics shutdown", "err", err)
	}
	logger.Info("server stopped")
}
