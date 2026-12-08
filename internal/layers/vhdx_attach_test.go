//go:build windows

package layers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

// The host semaphore admits as many holders as it has slots, across every
// handle to it by name, as shims in separate processes hold it, and admits
// the next waiter when a holder releases.
func TestVHDXAttachSlots(t *testing.T) {
	name := fmt.Sprintf(`Local\hcsshim-vhdx-attach-test-%d`, os.Getpid())
	a := &hostSemaphore{name: name, slots: 2}
	b := &hostSemaphore{name: name, slots: 2}
	ctx := context.Background()

	r1, err := a.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := b.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := a.acquire(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a third holder got a slot of two: %v", err)
	}

	got := make(chan error, 1)
	go func() {
		r, err := b.acquire(ctx)
		if err == nil {
			r()
		}
		got <- err
	}()
	r1()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the waiter did not get the released slot")
	}
	r2()
}
