package shop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// Inventory reserves stock for an order (the inventory service). A nil
// Inventory means orders are taken without reserving stock.
type Inventory interface {
	Reserve(ctx context.Context, productID int64, quantity int32) error
}

var (
	// ErrOutOfStock means the product has too few units left.
	ErrOutOfStock = errors.New("out of stock")
	// ErrInventoryUnavailable means the inventory service did not answer in
	// time or answered with an error: the order cannot be taken right now.
	ErrInventoryUnavailable = errors.New("inventory unavailable")
)

// InventoryClient calls the inventory service over HTTP. Its transport is
// instrumented, so each call is a client span and carries the trace context
// in a W3C traceparent header: the inventory service's spans join the
// order's trace.
type InventoryClient struct {
	base    string
	timeout time.Duration
	http    *http.Client
}

// NewInventoryClient returns a client for the service at base (for example
// http://inventory:8083) that gives up on a call after timeout.
func NewInventoryClient(base string, timeout time.Duration, opts ...otelhttp.Option) *InventoryClient {
	return &InventoryClient{
		base:    strings.TrimRight(base, "/"),
		timeout: timeout,
		http:    &http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport, opts...)},
	}
}

// Reserve implements Inventory.
func (c *InventoryClient) Reserve(ctx context.Context, productID int64, quantity int32) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	body, err := json.Marshal(map[string]any{"product_id": productID, "quantity": quantity})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/reservations", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: no answer within %s: %w", ErrInventoryUnavailable, c.timeout, err)
		}
		return fmt.Errorf("%w: %w", ErrInventoryUnavailable, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated:
		return nil
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusConflict:
		return ErrOutOfStock
	}
	return fmt.Errorf("%w: it answered %s", ErrInventoryUnavailable, resp.Status)
}
