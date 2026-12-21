// Package stock is the inventory service's stock table: how many units of
// each product are left, and the reservations taken from them.
//
// It is held in memory and seeded deterministically for the demo shop's
// products. Its job in InfraScope is to be a second service on the order
// path, so a trace crosses a service boundary; durability is not the point.
package stock

import (
	"errors"
	"fmt"
	"sync"
)

var (
	// ErrUnknownProduct means no product has that ID.
	ErrUnknownProduct = errors.New("unknown product")
	// ErrInsufficient means the product has fewer units left than asked for.
	ErrInsufficient = errors.New("insufficient stock")
	// ErrInvalidQuantity means the quantity is not a positive number.
	ErrInvalidQuantity = errors.New("quantity must be positive")
)

// Reservation is units taken from a product's stock.
type Reservation struct {
	ID        int64 `json:"reservation_id"`
	ProductID int64 `json:"product_id"`
	Quantity  int32 `json:"quantity"`
	Remaining int64 `json:"remaining"` // units of the product left afterwards
}

// Table holds the stock of products 1 to Products. It is safe for
// concurrent use.
type Table struct {
	mu        sync.Mutex
	available []int64 // index = product ID − 1
	nextID    int64
}

// New returns a table of products 1 to products with initial units each.
func New(products int, initial int64) (*Table, error) {
	if products <= 0 || initial < 0 {
		return nil, fmt.Errorf("stock: want a positive product count and non-negative stock, got %d and %d", products, initial)
	}
	available := make([]int64, products)
	for i := range available {
		available[i] = initial
	}
	return &Table{available: available}, nil
}

// Reserve takes quantity units of a product, or nothing at all.
func (t *Table) Reserve(productID int64, quantity int32) (Reservation, error) {
	if quantity <= 0 {
		return Reservation{}, ErrInvalidQuantity
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if productID < 1 || productID > int64(len(t.available)) {
		return Reservation{}, ErrUnknownProduct
	}
	left := &t.available[productID-1]
	if *left < int64(quantity) {
		return Reservation{}, ErrInsufficient
	}
	*left -= int64(quantity)
	t.nextID++
	return Reservation{ID: t.nextID, ProductID: productID, Quantity: quantity, Remaining: *left}, nil
}

// Available returns the units left of a product.
func (t *Table) Available(productID int64) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if productID < 1 || productID > int64(len(t.available)) {
		return 0, ErrUnknownProduct
	}
	return t.available[productID-1], nil
}
