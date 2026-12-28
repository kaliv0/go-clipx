//go:build linux && !android

package clipx

import (
	"context"
	"os"
	"testing"
	"time"
)

func reconnectEvery(t *testing.T, d time.Duration) {
	old := wlReconnectInterval
	wlReconnectInterval = d
	t.Cleanup(func() { wlReconnectInterval = old })
}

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

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %s within 3s", what)
		}
	}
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

func TestFakeWaylandWatchSensitive(t *testing.T) {
	answers := make(chan string, 3)
	f := &fakeWayland{receive: func(p *os.File) { content(<-answers)(p) }}
	f.start(t)
	ch := startWatch(t, FmtText)
	dev := <-f.devices
	answers <- "password"
	answers <- "password"
	answers <- "text"
	dev.offer("UTF8_STRING", x11SensitiveTarget)
	dev.offer("UTF8_STRING") // must not change the answer for the first one
	dev.offer("UTF8_STRING")
	expect(t, ch, "password", true)
	expect(t, ch, "password", false)
	expect(t, ch, "text", false)
	if n := f.conns.Load(); n != 1 {
		t.Errorf("%d connections, want only the one that watches", n)
	}
}

func TestFakeWaylandWatchReconnect(t *testing.T) {
	reconnectEvery(t, 20*time.Millisecond)
	answers := make(chan string, 10)
	f := &fakeWayland{
		mimes:   []string{"UTF8_STRING"},
		receive: func(p *os.File) { content(<-answers)(p) },
		next:    make(chan []string, 1),
	}
	f.start(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	answers <- "old"
	ch := Watch(ctx, FmtText)
	dev := <-f.devices
	drop := func() { dev.w.c.Close() }
	pasted := func() {
		t.Helper()
		waitFor(t, "paste", func() bool { return len(answers) == 0 })
	}

	// Neither the content at the start nor delivered content is reported again.
	answers <- "old"
	drop()
	dev = <-f.devices
	pasted()
	answers <- "one"
	dev.offer("UTF8_STRING")
	expect(t, ch, "one", false)
	answers <- "one"
	drop()
	dev = <-f.devices
	pasted()

	// A compositor that shuts down clears the clipboard, and a new one starts empty.
	dev.w.request(dev.id, devEvtSelection, u32s(0))
	f.next <- nil
	drop()
	dev = <-f.devices
	answers <- "one"
	dev.offer("UTF8_STRING")
	pasted()

	// Copied while the compositor was away.
	answers <- "password"
	f.next <- []string{"UTF8_STRING", x11SensitiveTarget}
	dev.w.request(wlDisplayID, 0, append(u32s(1, 0), wlEncodeString("failure")...))
	dev = <-f.devices
	expect(t, ch, "password", true)
	answers <- "two"
	drop()
	dev = <-f.devices
	expect(t, ch, "two", false)

	// The attempts are spaced, and go on until one succeeds.
	f.refuse.Store(true)
	before := f.conns.Load()
	drop()
	time.Sleep(200 * time.Millisecond)
	if n := f.conns.Load() - before; n < 2 || n > 10 {
		t.Errorf("%d attempts in 200ms, want about one every 20ms", n)
	}
	answers <- "three"
	f.refuse.Store(false)
	expect(t, ch, "three", false)

	if n := f.open.Load(); n != 1 {
		t.Errorf("%d open connections, want 1", n)
	}
	cancel()
	within(t, 3*time.Second, "Watch after cancel", func() {
		for d := range ch {
			t.Errorf("Watch delivered %q", d.Bytes)
		}
	})
	waitFor(t, "end of the last connection", func() bool { return f.open.Load() == 0 })
}

func TestFakeWaylandWatchCancelReconnect(t *testing.T) {
	for name, tt := range map[string]struct {
		interval time.Duration
		silent   int32
	}{
		"waiting":         {time.Hour, 0},
		"connecting":      {time.Millisecond, 1},
		"reading content": {time.Millisecond, 2},
	} {
		t.Run(name, func(t *testing.T) {
			reconnectEvery(t, tt.interval)
			f := &fakeWayland{}
			f.start(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch := Watch(ctx, FmtText)
			dev := <-f.devices
			f.silent.Store(tt.silent)
			dev.w.c.Close()
			if tt.silent > 0 {
				waitFor(t, "second connection", func() bool { return f.conns.Load() == 2 })
			} else {
				waitFor(t, "end of the connection", func() bool { return f.open.Load() == 0 })
			}
			time.Sleep(20 * time.Millisecond)
			select {
			case _, ok := <-ch:
				t.Fatalf("a value or the end (%v) before the cancel", ok)
			default:
			}
			cancel()
			within(t, time.Second, "canceled Watch", func() {
				for range ch {
				}
			})
			waitFor(t, "end of the connections", func() bool { return f.open.Load() == 0 })
		})
	}
}

func TestFakeWaylandWatchFirstConnectionFails(t *testing.T) {
	reconnectEvery(t, time.Millisecond)
	f := &fakeWayland{}
	f.start(t)
	f.refuse.Store(true)
	within(t, time.Second, "Watch", func() {
		for range Watch(context.Background(), FmtText) {
		}
	})
	time.Sleep(20 * time.Millisecond)
	if n := f.conns.Load(); n != 1 {
		t.Errorf("%d connections, want no other attempt", n)
	}
}

// TestFakeWaylandWatchFailedRead has an app fail to hand over its copy.
func TestFakeWaylandWatchFailedRead(t *testing.T) {
	shortCeiling(t, 100*time.Millisecond)
	reconnectEvery(t, 20*time.Millisecond)
	stalled := make(chan struct{}, 10)
	answers := make(chan func(*os.File), 10)
	f := &fakeWayland{mimes: []string{"UTF8_STRING"}, receive: func(p *os.File) { (<-answers)(p) }}
	f.start(t)

	// Content that could not be read at the start is not new after a reconnect.
	answers <- stall(t, stalled)
	ch := startWatch(t, FmtText)
	dev := <-f.devices
	answers <- content("old")
	dev.w.c.Close()
	dev = <-f.devices
	waitFor(t, "paste", func() bool { return len(answers) == 0 })

	// A new copy is read again until that works, also right after a reconnect.
	answers <- stall(t, stalled)
	answers <- stall(t, stalled)
	answers <- content("new")
	dev.offer("UTF8_STRING")
	expect(t, ch, "new", false)
	if n := f.conns.Load(); n != 4 {
		t.Errorf("%d connections, want 4", n)
	}

	// Content that was reported before is not repeated after a failure.
	<-f.devices
	dev = <-f.devices
	answers <- stall(t, stalled)
	answers <- content("new")
	dev.offer("UTF8_STRING")
	dev = <-f.devices
	waitFor(t, "paste", func() bool { return len(answers) == 0 })
	answers <- content("last")
	dev.offer("UTF8_STRING")
	expect(t, ch, "last", false)
}

func TestFakeWaylandWatchFinishedDevice(t *testing.T) {
	reconnectEvery(t, time.Millisecond)
	f := &fakeWayland{receive: content("new"), next: make(chan []string, 1)}
	f.start(t)
	ch := startWatch(t, FmtText)
	dev := <-f.devices
	f.next <- []string{"UTF8_STRING"}
	dev.w.request(dev.id, 2, nil)
	expect(t, ch, "new", false)
}

// Version 1 of the wlroots protocol has no primary selection.
func TestFakeWaylandWatchNoPrimary(t *testing.T) {
	f := &fakeWayland{manager: "zwlr_data_control_manager_v1"}
	f.start(t)
	within(t, 3*time.Second, "Watch", func() {
		if d, ok := <-Watch(context.Background(), FmtText, FromPrimary()); ok {
			t.Errorf("Watch delivered %q", d.Bytes)
		}
	})
	waitFor(t, "end of the connection", func() bool { return f.open.Load() == 0 })
}
