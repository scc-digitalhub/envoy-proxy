// Command tunnel-gateway is the server side of the TCP tunnel protocol
// (docs/tunnel-protocol.md). It runs as a sidecar next to Envoy in the proxy
// pod and listens on 127.0.0.1 only; Envoy forwards /v1/tcp to it.
//
//	tunnel-gateway              serve (configuration from the environment)
//	tunnel-gateway healthcheck  exit 0 if the local /healthz answers 200
//
// On SIGTERM it stops accepting tunnels (503 draining), closes its sessions
// with 1001 within DRAIN_TIMEOUT, keeps answering 503 draining until
// STOP_AFTER has passed since the signal (Envoy's drain window), then exits.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/scc-digitalhub/envoy-proxy/internal/tunnel"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := serve(log); err != nil {
		log.Error("tunnel gateway stopped", "error", err.Error())
		os.Exit(1)
	}
}

func serve(log *slog.Logger) error {
	cfg, err := tunnel.ConfigFromEnv(os.Getenv)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	g, err := tunnel.New(cfg, log)
	if err != nil {
		return err
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           g,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	log.Info("tunnel gateway listening", "address", addr)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	select {
	case err := <-served:
		return err
	case <-stop:
	}

	stopped := time.Now()
	log.Info("tunnel gateway draining", "sessions", g.Active())
	ctx, cancel := context.WithTimeout(context.Background(), cfg.DrainTimeout)
	g.Drain(ctx)
	cancel()
	// Envoy keeps serving during its own drain window: answer 503 draining
	// until it ends, rather than leave requests without a reason.
	time.Sleep(time.Until(stopped.Add(cfg.StopAfter)))
	if err := srv.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	log.Info("tunnel gateway stopped", "sessions", g.Active())
	return nil
}

// healthcheck calls the local /healthz; used by the container's liveness probe.
func healthcheck() int {
	cfg := tunnel.DefaultConfig()
	if v := os.Getenv("LISTEN_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			cfg.Port = p
		}
	}
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Port)) + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, resp.Status)
		return 1
	}
	return 0
}
