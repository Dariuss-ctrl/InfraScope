// Package config loads the inventory service's settings from environment
// variables.
package config

import (
	"fmt"
	"os"
	"strconv"
)

// DefaultHTTPAddr is the listen address used when INVENTORY_HTTP_ADDR is unset.
const DefaultHTTPAddr = ":8083"

// Config holds every setting the inventory service reads at startup.
type Config struct {
	HTTPAddr string
	// Products is how many products have stock: 1 to Products. It matches
	// the demo shop's seeded products (DEMO_SEED_PRODUCTS).
	Products int
	// InitialStock is the units each product starts with. The default is
	// far more than the demo load reserves, so stock never runs out.
	InitialStock int64
}

// Load reads the configuration from the process environment.
func Load() (Config, error) {
	return load(os.Getenv)
}

func load(getenv func(string) string) (Config, error) {
	cfg := Config{HTTPAddr: DefaultHTTPAddr, Products: 10_000, InitialStock: 1_000_000}
	if v := getenv("INVENTORY_HTTP_ADDR"); v != "" {
		cfg.HTTPAddr = v
	}
	if raw := getenv("INVENTORY_PRODUCTS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("INVENTORY_PRODUCTS: want a positive integer, got %q", raw)
		}
		cfg.Products = n
	}
	if raw := getenv("INVENTORY_INITIAL_STOCK"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			return Config{}, fmt.Errorf("INVENTORY_INITIAL_STOCK: want a non-negative integer, got %q", raw)
		}
		cfg.InitialStock = n
	}
	return cfg, nil
}
