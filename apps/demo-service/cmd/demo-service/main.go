// Command demo-service is the toy shop that InfraScope observes: an
// OpenTelemetry-instrumented HTTP API over PostgreSQL that can reproduce the
// failure scenarios in docs/SPEC.md, section 9.
//
// Usage:
//
//	demo-service                         run the server
//	demo-service healthcheck             probe the local /healthz endpoint and exit 0 or 1
//	demo-service fault error_rate=<0-1>  scenario S2: make that share of POST /orders fail
//	demo-service fault off               scenario S2: orders stop failing
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"infrascope/demo-service/internal/config"
	"infrascope/demo-service/internal/shop"
	"infrascope/demo-service/internal/telemetry"
)

const serviceVersion = "0.2.0"

func main() {
	if len(os.Args) > 1 {
		addr := os.Getenv("DEMO_HTTP_ADDR")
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
		slog.Error("demo-service stopped", "error", err)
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

	version := serviceVersion
	if cfg.ServiceVersion != "" {
		version = cfg.ServiceVersion
	}
	shutdownTelemetry, err := telemetry.Setup(ctx, "demo-service", version)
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

	logger := telemetry.Logger("infrascope/demo-service")
	slog.SetDefault(logger)

	pool, err := shop.Connect(ctx, cfg.DatabaseURL, cfg.SlowQueryThreshold, logger)
	if err != nil {
		return err
	}
	defer pool.Close()

	store := shop.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		return err
	}
	seedStart := time.Now()
	seeded, err := store.Seed(ctx, shop.SeedSize{
		Products:  cfg.SeedProducts,
		Customers: cfg.SeedCustomers,
		Orders:    cfg.SeedOrders,
	})
	if err != nil {
		return err
	}
	if seeded {
		logger.Info("seeded demo data",
			"products", cfg.SeedProducts, "orders", cfg.SeedOrders, "duration", time.Since(seedStart))
	}

	// The deliberate bad release: a share of storage calls fail, so DeployRadar
	// has a real error-rate regression to find (docs/demo-script.md).
	repo := shop.WithFaults(store, cfg.FaultErrorRate, rand.Float64)
	if cfg.FaultErrorRate > 0 {
		logger.Warn("fault injection on", "error_rate", cfg.FaultErrorRate, "service.version", version)
	}

	// Orders reserve stock in the inventory service, a second service on the
	// request path, so an order's trace crosses a service boundary.
	var inventory shop.Inventory
	if cfg.InventoryURL != "" {
		inventory = shop.NewInventoryClient(cfg.InventoryURL, cfg.InventoryTimeout)
		logger.Info("orders reserve stock", "inventory", cfg.InventoryURL, "timeout", cfg.InventoryTimeout)
	}

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           shop.Instrument(shop.NewHandler(repo, inventory, shop.NewFaults(rand.Float64), logger)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.HTTPAddr)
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

// healthcheck probes the server's own liveness endpoint and returns an exit
// code. The image is distroless, so the binary checks itself.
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

// fault sets the S2 fault switch of the server running in this container.
// The switch answers only from loopback, which is why it is a subcommand
// run inside the container rather than a request from the host.
func fault(addr string, args []string) int {
	rate, ok := parseFaultArgs(args)
	if !ok {
		fmt.Fprintln(os.Stderr, "usage: demo-service fault error_rate=<0 to 1> | demo-service fault off")
		return 2
	}
	url, err := loopbackURL(addr, "/admin/faults")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	body, _ := json.Marshal(map[string]float64{"error_rate": rate})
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
	fmt.Printf("demo-service fault switch: %s", out)
	return 0
}

// parseFaultArgs reads "off" or "error_rate=<n>". The range is the
// server's to check, so it says what is wrong in one place.
func parseFaultArgs(args []string) (float64, bool) {
	if len(args) != 1 {
		return 0, false
	}
	if args[0] == "off" {
		return 0, true
	}
	raw, ok := strings.CutPrefix(args[0], "error_rate=")
	if !ok {
		return 0, false
	}
	rate, err := strconv.ParseFloat(raw, 64)
	return rate, err == nil
}

// loopbackURL turns a listen address such as ":8082" into a loopback URL.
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
