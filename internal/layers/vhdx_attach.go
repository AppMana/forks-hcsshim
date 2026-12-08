//go:build windows

package layers

import (
	"context"
	"errors"
)

// hostSemaphore bounds how many holders, in every process on the host, hold
// one of its slots at once.
type hostSemaphore struct {
	name  string
	slots int32
}

// acquire waits for a slot, or for ctx to end, and returns the release of
// the slot it took.
func (s *hostSemaphore) acquire(ctx context.Context) (func(), error) {
	return nil, errors.New("not implemented")
}
