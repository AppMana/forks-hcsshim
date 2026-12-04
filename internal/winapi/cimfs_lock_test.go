//go:build windows

package winapi

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const probeMutexEnv = "HCSSHIM_TEST_PROBE_NAMED_MUTEX"

// TestMain lets the test binary act as a second process that probes whether a
// named mutex is free. A separate process can never be the owning thread, so
// the probe cannot be satisfied by a recursive acquire.
func TestMain(m *testing.M) {
	if name := os.Getenv(probeMutexEnv); name != "" {
		os.Exit(probeNamedMutex(name))
	}
	os.Exit(m.Run())
}

func probeNamedMutex(name string) int {
	ptr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 2
	}
	h, err := windows.OpenMutex(windows.SYNCHRONIZE|windows.MUTEX_MODIFY_STATE, false, ptr)
	if err != nil {
		return 2
	}
	defer windows.CloseHandle(h) //nolint:errcheck
	event, err := windows.WaitForSingleObject(h, 0)
	switch {
	case err != nil:
		return 2
	case event == windows.WAIT_OBJECT_0 || event == windows.WAIT_ABANDONED:
		_ = windows.ReleaseMutex(h)
		if event == windows.WAIT_ABANDONED {
			return 3
		}
		return 0
	default:
		return 1
	}
}

// A Windows mutex is owned by the OS thread that acquired it, and only that
// thread can release it. A goroutine that holds the lock across a blocking
// system call can resume on another thread; Unlock must still leave the named
// mutex free for other processes.
func TestNamedCimLockSurvivesThreadMigration(t *testing.T) {
	name := fmt.Sprintf(`Local\hcsshim-test-cimfs-lock-%d-%d`, os.Getpid(), time.Now().UnixNano())
	l := &namedCimLock{name: name}

	stop := make(chan struct{})
	defer close(stop)
	for i := 0; i < 4*runtime.GOMAXPROCS(0); i++ {
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
					runtime.Gosched()
				}
			}
		}()
	}

	var migrations atomic.Int64
	for i := 0; i < 100; i++ {
		l.Lock()
		before := windows.GetCurrentThreadId()
		// A blocking system call, like the cimfs.sys calls this lock guards:
		// its P is handed off while it blocks and, with every P busy, the
		// goroutine resumes on whichever thread next has a P.
		_ = windows.SleepEx(20, false)
		if windows.GetCurrentThreadId() != before {
			migrations.Add(1)
		}
		l.Unlock()

		probe := exec.Command(os.Args[0], "-test.run=^$")
		probe.Env = append(os.Environ(), probeMutexEnv+"="+name)
		err := probe.Run()
		code := 0
		if exitErr, ok := err.(*exec.ExitError); ok { //nolint:errorlint
			code = exitErr.ExitCode()
		} else if err != nil {
			t.Fatalf("probe: %v", err)
		}
		switch code {
		case 0:
		case 1:
			t.Fatalf("iteration %d: %s is still owned after Unlock (%d thread migrations while held)", i, name, migrations.Load())
		case 3:
			t.Fatalf("iteration %d: %s was abandoned by its owner", i, name)
		default:
			t.Fatalf("iteration %d: probe failed with exit code %d", i, code)
		}
	}
	t.Logf("%d of 100 lock holds changed thread", migrations.Load())
}
