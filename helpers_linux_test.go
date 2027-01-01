//go:build linux && !android

package clipx

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

// x11Ready skips when there is no X server to talk to.
func x11Ready(t *testing.T) {
	t.Helper()
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		t.Skip("Wayland session; this covers the X11 selection path")
	}
	if err := x11Test(); err != nil {
		t.Skipf("X11 unavailable: %v", err)
	}
}

// wlReady skips outside a Wayland session or without the given wl-clipboard tool.
func wlReady(t *testing.T, tool string) {
	t.Helper()
	if os.Getenv("WAYLAND_DISPLAY") == "" {
		t.Skip("not a Wayland session (WAYLAND_DISPLAY unset)")
	}
	if _, err := exec.LookPath(tool); err != nil {
		t.Skipf("%s not found", tool)
	}
}

// within fails the test if fn takes longer than d, instead of hanging.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s still running after %v", what, d)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %s within 3s", what)
		}
	}
}

// setFor changes a package variable until the end of the test.
func setFor[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// shortCeiling lowers the package limits where no ctx deadline can stand in.
func shortCeiling(t *testing.T, d time.Duration) { shortLimits(t, d, d) }

func shortLimits(t *testing.T, idle, total time.Duration) {
	setFor(t, &ioIdleTimeout, idle)
	setFor(t, &ioTotalTimeout, total)
}

func setStallTimeout(t *testing.T, d time.Duration) { setFor(t, &pasteStallTimeout, d) }

func reconnectEvery(t *testing.T, d time.Duration) { setFor(t, &wlReconnectInterval, d) }

// startWatch ends the watch with the test, before shortened intervals are restored.
func startWatch(t *testing.T, opts ...Option) <-chan Data {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var ch <-chan Data
	within(t, 3*time.Second, "Watch setup", func() { ch = Watch(ctx, opts...) })
	t.Cleanup(func() {
		cancel()
		within(t, 3*time.Second, "canceled Watch", func() {
			for range ch {
			}
		})
	})
	return ch
}

func expect(t *testing.T, ch <-chan Data, want string, secret bool) {
	t.Helper()
	within(t, 3*time.Second, "delivery of "+want, func() {
		d, ok := <-ch
		if !ok || string(d.Bytes) != want || d.Format != FmtText || d.Sensitive != secret {
			t.Errorf("Watch delivered (%q, format %d, sensitive %v, %v), want %q, sensitive %v",
				d.Bytes, d.Format, d.Sensitive, ok, want, secret)
		}
	})
}

// fired waits for the value on the channel of a write, and closed for its end.
func fired(t *testing.T, changed <-chan struct{}, within time.Duration) {
	t.Helper()
	select {
	case _, ok := <-changed:
		if !ok {
			t.Fatal("the channel of the write was closed without a value")
		}
	case <-time.After(within):
		t.Fatalf("the channel of the write did not fire within %v", within)
	}
}

func closed(t *testing.T, changed <-chan struct{}, within time.Duration) {
	t.Helper()
	select {
	case _, ok := <-changed:
		if ok {
			t.Fatal("the channel of the write fired twice")
		}
	case <-time.After(within):
		t.Fatalf("the channel of the write was not closed within %v", within)
	}
}
