//go:build windows

package winapi

import (
	"runtime"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

// namedCimLock serializes cimfs.sys calls within this process (local) and
// across every process on the host that links this package (the named
// mutex): containerd, containerd-shim-runhcs-v1 and any other client that
// mounts or writes CIMs. Concurrent cimfs.sys mount/dismount and image
// lifecycle calls crash Windows Server 2022 (bugchecks 0x44
// MULTIPLE_IRP_COMPLETE_REQUESTS and 0x1ca SYNTHETIC_WATCHDOG_TIMEOUT).
type namedCimLock struct {
	name   string
	local  sync.Mutex
	once   sync.Once
	handle windows.Handle
}

func (l *namedCimLock) init() {
	ptr, err := windows.UTF16PtrFromString(l.name)
	if err != nil {
		return
	}
	h, err := windows.CreateMutex(nil, false, ptr)
	if err != nil && h == 0 && strings.HasPrefix(l.name, `Global\`) {
		// Callers that may not create Global\ objects fall back to their session.
		if lptr, lerr := windows.UTF16PtrFromString(`Local\` + strings.TrimPrefix(l.name, `Global\`)); lerr == nil {
			h, _ = windows.CreateMutex(nil, false, lptr)
		}
	}
	l.handle = h
}

// Lock pins the calling goroutine to its OS thread until Unlock: a Windows
// mutex is owned by the thread that acquired it and only that thread can
// release it.
func (l *namedCimLock) Lock() {
	l.local.Lock()
	l.once.Do(l.init)
	runtime.LockOSThread()
	if l.handle != 0 {
		// Both WAIT_OBJECT_0 and WAIT_ABANDONED grant ownership of the mutex.
		_, _ = windows.WaitForSingleObject(l.handle, windows.INFINITE)
	}
}

func (l *namedCimLock) Unlock() {
	if l.handle != 0 {
		_ = windows.ReleaseMutex(l.handle)
	}
	runtime.UnlockOSThread()
	l.local.Unlock()
}

var (
	cimMountMu          = &namedCimLock{name: `Global\hcsshim-cimfs-mount`}
	cimImageLifecycleMu = &namedCimLock{name: `Global\hcsshim-cimfs-image-lifecycle`}
)
