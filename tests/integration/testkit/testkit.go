package testkit

import (
	"io"
	"testing"
	"time"
)

func WaitUntil(tb testing.TB, timeout time.Duration, desc string, check func() bool) {
	tb.Helper()
	if check() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case <-ticker.C:
			if check() {
				return
			}
		case <-deadline.C:
			if check() {
				return
			}
			tb.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
	}
}

func AwaitSignal(tb testing.TB, ch <-chan struct{}, timeout time.Duration, desc string) {
	tb.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		tb.Fatalf("timed out after %s waiting for %s", timeout, desc)
	}
}

func AwaitValue[T any](tb testing.TB, ch <-chan T, timeout time.Duration, desc string) T {
	tb.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		tb.Fatalf("timed out after %s waiting for %s", timeout, desc)
		var zero T
		return zero
	}
}

func MustClose(tb testing.TB, c io.Closer, desc string) {
	tb.Helper()
	if c == nil {
		return
	}
	if err := c.Close(); err != nil {
		tb.Fatalf("close %s: %v", desc, err)
	}
}

func ExtractHelperMode(args []string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--" {
			return args[i+1]
		}
	}
	return ""
}
