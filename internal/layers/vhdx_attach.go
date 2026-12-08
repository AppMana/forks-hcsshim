//go:build windows

package layers

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Microsoft/hcsshim/internal/winapi"
)

// hostSemaphore bounds how many holders, in every process on the host, hold
// one of its slots at once.
type hostSemaphore struct {
	name  string
	slots int32

	once   sync.Once
	handle windows.Handle
	err    error
}

func (s *hostSemaphore) open() {
	name, err := windows.UTF16PtrFromString(s.name)
	if err != nil {
		s.err = err
		return
	}
	h, err := winapi.CreateSemaphore(nil, s.slots, s.slots, name)
	if err != nil && strings.HasPrefix(s.name, `Global\`) {
		// A caller that may not create Global\ objects falls back to its
		// session.
		local, lErr := windows.UTF16PtrFromString(`Local\` + strings.TrimPrefix(s.name, `Global\`))
		if lErr != nil {
			s.err = lErr
			return
		}
		h, err = winapi.CreateSemaphore(nil, s.slots, s.slots, local)
	}
	if err != nil {
		s.err = fmt.Errorf("create semaphore %s: %w", s.name, err)
		return
	}
	s.handle = h
}

// acquireWait is how long acquire waits on the semaphore before it looks at
// its context again.
const acquireWait = 100 * time.Millisecond

// acquire waits for a slot, or for ctx to end, and returns the release of
// the slot it took.
func (s *hostSemaphore) acquire(ctx context.Context) (func(), error) {
	s.once.Do(s.open)
	if s.err != nil {
		return nil, s.err
	}
	for {
		ev, err := windows.WaitForSingleObject(s.handle, uint32(acquireWait/time.Millisecond))
		if err != nil {
			return nil, fmt.Errorf("wait for semaphore %s: %w", s.name, err)
		}
		if ev == windows.WAIT_OBJECT_0 {
			var once sync.Once
			return func() {
				once.Do(func() { _ = winapi.ReleaseSemaphore(s.handle, 1, nil) })
			}, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

// vhdxAttachSlots is how many vhdx scratches the host activates and
// prepares at once, across every shim. Of 256 containers started at once
// over one chain, 8 at a time was the only bound with no failures on both
// Windows Server 2022 and 2025; unbounded attaches stalled on 2025.
const vhdxAttachSlots = 8

var vhdxAttach = &hostSemaphore{name: `Global\hcsshim-vhdx-attach`, slots: vhdxAttachSlots}
