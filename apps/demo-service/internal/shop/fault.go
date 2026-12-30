package shop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
)

// Faults is the runtime fault switch of scenario S2: a share of POST /orders
// fail, as if the order code had a bug that only some orders hit. It starts
// off, is set through POST /admin/faults, and resets when the process
// restarts. It is safe for concurrent use.
type Faults struct {
	rate   atomic.Uint64 // math.Float64bits of the share, 0 to 1
	random func() float64
}

// NewFaults returns the switch, off. random returns a number in [0, 1), for
// example rand.Float64.
func NewFaults(random func() float64) *Faults {
	return &Faults{random: random}
}

// ErrorRate is the share of orders currently made to fail.
func (f *Faults) ErrorRate() float64 { return math.Float64frombits(f.rate.Load()) }

// SetErrorRate makes a share rate (0 to 1) of orders fail; 0 turns it off.
func (f *Faults) SetErrorRate(rate float64) { f.rate.Store(math.Float64bits(rate)) }

// orderFault returns the error to fail this order with, or nil.
func (f *Faults) orderFault() error {
	rate := f.ErrorRate()
	if rate <= 0 || f.random() >= rate {
		return nil
	}
	return &OrderFaultError{Rate: rate}
}

// OrderFaultError is the exception scenario S2 injects. It is a type of its
// own, so the exception event and the ERROR log name it, and a person
// reading either can tell an injected failure from a real one.
type OrderFaultError struct {
	Rate float64
}

func (e *OrderFaultError) Error() string {
	return fmt.Sprintf("order failed: injected by the S2 fault switch (error_rate %g)", e.Rate)
}

// ErrInjectedFault is the error a faulty repository returns. It reaches the
// client as an ordinary 500, and the span and log as a recorded error, so
// the "bad release" looks exactly like a real one from the outside.
var ErrInjectedFault = errors.New("injected fault (DEMO_FAULT_ERROR_RATE)")

// WithFaults returns repo with a share rate (0 to 1) of its calls failing.
// random returns a number in [0, 1), for example rand.Float64. Faults happen
// after routing and validation, so a faulty call is reported under its real
// route, and requests rejected with 400 or 404 are never affected.
func WithFaults(repo Repository, rate float64, random func() float64) Repository {
	if rate <= 0 {
		return repo
	}
	return &faultyRepository{next: repo, rate: rate, random: random}
}

type faultyRepository struct {
	next   Repository
	rate   float64
	random func() float64
}

func (f *faultyRepository) fail() bool {
	return f.random() < f.rate
}

func (f *faultyRepository) ListProducts(ctx context.Context, limit, offset int) ([]Product, error) {
	if f.fail() {
		return nil, ErrInjectedFault
	}
	return f.next.ListProducts(ctx, limit, offset)
}

func (f *faultyRepository) GetProduct(ctx context.Context, id int64) (Product, error) {
	if f.fail() {
		return Product{}, ErrInjectedFault
	}
	return f.next.GetProduct(ctx, id)
}

func (f *faultyRepository) OrdersByCustomer(ctx context.Context, email string, limit int) ([]Order, error) {
	if f.fail() {
		return nil, ErrInjectedFault
	}
	return f.next.OrdersByCustomer(ctx, email, limit)
}

func (f *faultyRepository) CreateOrder(ctx context.Context, email string, productID int64, quantity int32) (Order, error) {
	if f.fail() {
		return Order{}, ErrInjectedFault
	}
	return f.next.CreateOrder(ctx, email, productID, quantity)
}

func (f *faultyRepository) GetOrder(ctx context.Context, id int64) (Order, error) {
	if f.fail() {
		return Order{}, ErrInjectedFault
	}
	return f.next.GetOrder(ctx, id)
}
