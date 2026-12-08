package abi

import (
	"errors"
	"testing"

	"github.com/nmeilick/wisp/vt/internal/engine"
)

func TestAllocRejectsOversizedRequests(t *testing.T) {
	in, err := New(64 << 20)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	err = in.Do(func(*engine.Module) error {
		if _, err := in.Alloc(-8); !errors.Is(err, ErrTooLarge) {
			t.Errorf("Alloc(-8): %v", err)
		}
		if _, err := in.AllocN(1<<31, 1); !errors.Is(err, ErrTooLarge) {
			t.Errorf("AllocN(2^31): %v", err)
		}
		if _, err := in.AllocN(1<<30, 4); !errors.Is(err, ErrTooLarge) {
			t.Errorf("AllocN overflowing int32: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
