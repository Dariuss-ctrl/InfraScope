// Command inventory is the demo shop's stock service: the demo service
// reserves stock here for every order, so a trace crosses two services.
//
// Usage:
//
//	inventory                    run the server
//	inventory healthcheck        probe the local /healthz endpoint and exit 0 or 1
//	inventory fault latency=2s   turn on scenario S3: every reservation waits 2s
//	inventory fault off          turn it off
//
// The healthcheck and fault subcommands exist because the container image
// is distroless: there is no shell or curl to reach the server with.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"infrascope/inventory/internal/api"
	"infrascope/inventory/internal/config"
	"infrascope/inventory/internal/stock"
	"infrascope/inventory/internal/telemetry"
)

const serviceVersion = "0.1.0"

func main() {
	if len(os.Args) > 1 {
		addr := os.Getenv("INVENTORY_HTTP_ADDR")
		if addr == "" {
			addr = config.DefaultHTTPAddr
		}
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(healthcheck(addr))
		case "fault":
			os.Exit(fault(addr, os.Args[2:]))
		}
	}
	if err := run(); err != nil {
		slog.Error("inventory stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	shutdownTelemetry, err := telemetry.Setup(ctx, "inventory", serviceVersion)
	if err != nil {
		return err
	}
	defer func() {
		// ctx is already cancelled at this point; flush with a fresh deadline.
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTelemetry(flushCtx); err != nil {
			slog.Error("flushing telemetry", "error", err)
		}
	}()
	logger := telemetry.Logger("infrascope/inventory")
	slog.SetDefault(logger)

	table, err := stock.New(cfg.Products, cfg.InitialStock)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           api.Instrument(api.NewHandler(table, &api.Faults{}, logger)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		// Room for the largest injected latency on top of the request itself.
		WriteTimeout: api.MaxInjectedLatency + 15*time.Second,
		IdleTimeout:  60 * time.Second,
		ErrorLog:     slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.HTTPAddr, "products", cfg.Products, "initial_stock", cfg.InitialStock)
		serveErr <- srv.ListenAndServe()
	}()
	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// healthcheck probes the server's own liveness endpoint.
func healthcheck(addr string) int {
	url, err := loopbackURL(addr, "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "unexpected status:", resp.Status)
		return 1
	}
	return 0
}

// fault sets the S3 fault switch of the server running in this container.
func fault(addr string, args []string) int {
	latency := ""
	switch {
	case len(args) == 1 && args[0] == "off":
		latency = "0s"
	case len(args) == 1 && strings.HasPrefix(args[0], "latency="):
		latency = strings.TrimPrefix(args[0], "latency=")
	default:
		fmt.Fprintln(os.Stderr, "usage: inventory fault latency=<duration> | inventory fault off")
		return 2
	}
	url, err := loopbackURL(addr, "/admin/faults")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	body, _ := json.Marshal(map[string]string{"latency": latency})
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "fault switch refused (%s): %s", resp.Status, out)
		return 1
	}
	fmt.Printf("inventory fault switch: %s", out)
	return 0
}

// loopbackURL turns a listen address such as ":8083" into a loopback URL.
func loopbackURL(addr, path string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + path, nil
}
