package stock

import (
	"errors"
	"sync"
	"testing"
)

func TestReserveTakesUnits(t *testing.T) {
	table, err := New(3, 10)
	if err != nil {
		t.Fatal(err)
	}
	r, err := table.Reserve(2, 4)
	if err != nil || r.ProductID != 2 || r.Quantity != 4 || r.Remaining != 6 || r.ID != 1 {
		t.Fatalf("Reserve = %+v, %v", r, err)
	}
	if left, _ := table.Available(2); left != 6 {
		t.Errorf("available = %d, want 6", left)
	}
	if left, _ := table.Available(1); left != 10 {
		t.Errorf("another product changed: %d", left)
	}
	if r2, _ := table.Reserve(2, 1); r2.ID != 2 {
		t.Errorf("second reservation ID = %d, want 2", r2.ID)
	}
}

func TestReserveIsAllOrNothing(t *testing.T) {
	table, _ := New(1, 3)
	if _, err := table.Reserve(1, 4); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("Reserve(4 of 3) = %v, want ErrInsufficient", err)
	}
	if left, _ := table.Available(1); left != 3 {
		t.Errorf("a refused reservation took units: %d left", left)
	}
	if _, err := table.Reserve(1, 3); err != nil {
		t.Errorf("exactly the remaining units: %v", err)
	}
}

func TestReserveRejectsBadInput(t *testing.T) {
	table, _ := New(5, 10)
	for _, id := range []int64{0, -1, 6} {
		if _, err := table.Reserve(id, 1); !errors.Is(err, ErrUnknownProduct) {
			t.Errorf("product %d: err = %v, want ErrUnknownProduct", id, err)
		}
	}
	for _, q := range []int32{0, -3} {
		if _, err := table.Reserve(1, q); !errors.Is(err, ErrInvalidQuantity) {
			t.Errorf("quantity %d: err = %v, want ErrInvalidQuantity", q, err)
		}
	}
	if _, err := table.Available(9); !errors.Is(err, ErrUnknownProduct) {
		t.Errorf("Available(9) = %v", err)
	}
	if _, err := New(0, 1); err == nil {
		t.Error("zero products accepted")
	}
	if _, err := New(1, -1); err == nil {
		t.Error("negative stock accepted")
	}
}

func TestConcurrentReservationsNeverOversell(t *testing.T) {
	table, _ := New(1, 100)
	var (
		wg sync.WaitGroup
		mu sync.Mutex
		ok int
	)
	for range 150 {
		wg.Go(func() {
			if _, err := table.Reserve(1, 1); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if left, _ := table.Available(1); ok != 100 || left != 0 {
		t.Errorf("%d reservations succeeded with %d left, want exactly 100 and 0", ok, left)
	}
}
