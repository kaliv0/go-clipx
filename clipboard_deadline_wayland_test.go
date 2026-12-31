//go:build linux && !android

package clipx

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeWayland is an in-process compositor, so these tests run without a display.
type fakeWayland struct {
	manager  string              // offered in version 1, ext-data-control if empty
	mimes    []string            // offered to every new device, none if empty
	receive  func(pipe *os.File) // answers a paste, must not block
	syncs    int                 // sync requests answered per connection
	delay    time.Duration       // before each of these answers
	finished bool                // the device ends before the second of these answers
	beforeOK func(w *wlConn, source uint32)
	fail     func(w *wlConn) // runs instead of the second of these answers

	silent atomic.Int32  // if set, the first sync per connection without an answer
	refuse atomic.Bool   // drops new connections at once
	conns  atomic.Int32  // connections so far
	open   atomic.Int32  // connections not closed yet
	next   chan []string // replaces mimes for one device each, if not empty

	devices chan fakeObject // every data device created
	sources chan fakeObject // every source that became the selection
}

type fakeObject struct {
	w  *wlConn
	id uint32
}

func u32s(vs ...uint32) []byte {
	var b []byte
	for _, v := range vs {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return b
}

func (f *fakeWayland) start(t *testing.T) {
	t.Helper()
	if f.manager == "" {
		f.manager = "ext_data_control_manager_v1"
	}
	if f.syncs == 0 {
		f.syncs = 100
	}
	f.devices = make(chan fakeObject, 100)
	f.sources = make(chan fakeObject, 100)
	path := filepath.Join(t.TempDir(), "w")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	t.Setenv("WAYLAND_DISPLAY", path)
	old := useWayland
	useWayland = true
	t.Cleanup(func() { useWayland = old })
	go func() {
		for {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			go f.serve(&wlConn{c: c, nextID: 0xff000000, limit: &ioLimit{stop: func() bool { return true }}})
		}
	}()
}

func (f *fakeWayland) serve(w *wlConn) {
	f.conns.Add(1)
	f.open.Add(1)
	defer f.open.Add(-1)
	defer w.Close()
	if f.refuse.Load() {
		return
	}
	var registry, manager, device, source uint32
	syncs := 0
	for {
		obj, op, body, err := w.readEvent()
		if err != nil {
			return
		}
		switch {
		case obj == wlDisplayID && op == dispOpcodeGetRegistry:
			registry = binary.LittleEndian.Uint32(body)
			w.request(registry, 0, append(append(u32s(1), wlEncodeString("wl_seat")...), u32s(1)...))
			w.request(registry, 0, append(append(u32s(2), wlEncodeString(f.manager)...), u32s(1)...))
		case obj == wlDisplayID && op == dispOpcodeSync:
			if source != 0 && f.beforeOK != nil {
				f.beforeOK(w, source)
			}
			silent := int(f.silent.Load())
			if syncs++; syncs == 2 && f.fail != nil {
				f.fail(w)
			} else if syncs <= f.syncs && (silent == 0 || syncs < silent) {
				time.Sleep(f.delay)
				if f.finished && syncs == 2 {
					w.request(device, devEvtFinished, nil)
				}
				w.request(binary.LittleEndian.Uint32(body), 0, u32s(0))
			}
		case obj == registry && op == regOpcodeBind && binary.LittleEndian.Uint32(body) == 2:
			manager = binary.LittleEndian.Uint32(body[len(body)-4:])
		case obj == manager && op == mgrOpcodeGetDataDevice:
			device = binary.LittleEndian.Uint32(body)
			mimes := f.mimes
			select {
			case mimes = <-f.next:
			default:
			}
			if len(mimes) > 0 {
				fakeObject{w, device}.offer(mimes...)
			}
			f.devices <- fakeObject{w, device}
		case obj == device && op == devOpcodeSetSelection:
			source = binary.LittleEndian.Uint32(body)
			f.sources <- fakeObject{w, source}
		case obj >= 0xff000000 && op == offerOpcodeReceive:
			if fd, ok := w.nextFd(); ok {
				f.receive(os.NewFile(uintptr(fd), "paste"))
			}
		}
	}
}

// offer announces new content in one write, as nothing comes between these
// events of a real compositor.
func (d fakeObject) offer(mimes ...string) {
	var burst []byte
	event := func(obj uint32, op uint16, body []byte) {
		burst = append(append(burst, u32s(obj, uint32(8+len(body))<<16|uint32(op))...), body...)
	}
	id := d.w.newID()
	event(d.id, devEvtDataOffer, u32s(id))
	for _, m := range mimes {
		event(id, offerEvtOffer, wlEncodeString(m))
	}
	event(d.id, devEvtSelection, u32s(id))
	d.w.c.Write(burst)
}

// paste asks a source for text and returns the end to read it from.
func (s fakeObject) paste(t *testing.T) *os.File { return s.pasteAs(t, "UTF8_STRING") }

func (s fakeObject) pasteAs(t *testing.T, mime string) *os.File {
	r, wp, err := os.Pipe()
	if err != nil {
		t.Error(err)
		return nil
	}
	s.w.requestFd(s.id, srcEvtSend, wlEncodeString(mime), int(wp.Fd()))
	wp.Close()
	t.Cleanup(func() { r.Close() })
	return r
}

func content(s string) func(*os.File) {
	return func(p *os.File) {
		p.WriteString(s)
		p.Close()
	}
}

// stall answers a paste with part of the data and never closes the pipe.
func stall(t *testing.T, stalled chan<- struct{}) func(*os.File) {
	return func(p *os.File) {
		p.WriteString("part")
		t.Cleanup(func() { p.Close() })
		stalled <- struct{}{}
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

// shortCeiling lowers the package limits where no ctx deadline can stand in.
func shortCeiling(t *testing.T, d time.Duration) { shortLimits(t, d, d) }

func shortLimits(t *testing.T, idle, total time.Duration) {
	oldIdle, oldTotal := ioIdleTimeout, ioTotalTimeout
	ioIdleTimeout, ioTotalTimeout = idle, total
	t.Cleanup(func() { ioIdleTimeout, ioTotalTimeout = oldIdle, oldTotal })
}

func TestFakeWaylandReadStuckOwner(t *testing.T) {
	stalled := make(chan struct{}, 1)
	f := &fakeWayland{mimes: []string{"UTF8_STRING", x11SensitiveTarget}, receive: stall(t, stalled)}
	f.start(t)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	read := make(chan struct{})
	go func() {
		defer close(read)
		if b, err := Read(ctx, FmtText); b != nil || !errors.Is(err, ErrUnavailable) {
			t.Errorf("Read = (%q, %v), want (nil, ErrUnavailable)", b, err)
		}
	}()
	within(t, 3*time.Second, "paste request", func() { <-stalled })
	// The stuck Read holds the package lock at this point.
	within(t, 3*time.Second, "Sensitive", func() {
		if secret, err := Sensitive(context.Background()); !secret || err != nil {
			t.Errorf("Sensitive = (%v, %v), want (true, nil)", secret, err)
		}
	})
	within(t, 3*time.Second, "Read", func() { <-read })
}

func TestFakeWaylandReadCancel(t *testing.T) {
	stalled := make(chan struct{}, 1)
	f := &fakeWayland{mimes: []string{"UTF8_STRING"}, receive: stall(t, stalled)}
	f.start(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-stalled
		cancel()
	}()
	within(t, 3*time.Second, "canceled Read", func() {
		if b, err := Read(ctx, FmtText); b != nil || !errors.Is(err, context.Canceled) {
			t.Errorf("Read = (%q, %v), want (nil, context.Canceled)", b, err)
		}
	})
}

// The limits are well below ioIdleTimeout, so only the cancel can end the calls.
func TestFakeWaylandCancelSilentCompositor(t *testing.T) {
	for _, syncs := range []int{-1, 1} {
		f := &fakeWayland{syncs: syncs}
		f.start(t)
		for name, call := range map[string]func(context.Context) error{
			"Read":      func(ctx context.Context) error { _, err := Read(ctx, FmtText); return err },
			"Sensitive": func(ctx context.Context) error { _, err := Sensitive(ctx); return err },
			"Write":     func(ctx context.Context) error { _, err := Write(ctx, FmtText, []byte("x")); return err },
			"Formats":   func(ctx context.Context) error { Formats(ctx); return ctx.Err() },
			"Watch": func(ctx context.Context) error {
				for range Watch(ctx, FmtText) {
				}
				return ctx.Err()
			},
		} {
			t.Run(fmt.Sprintf("%s/%d", name, syncs), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(50*time.Millisecond, cancel)
				within(t, time.Second, name, func() {
					if err := call(ctx); !errors.Is(err, context.Canceled) {
						t.Errorf("%s = %v, want context.Canceled", name, err)
					}
				})
			})
		}
	}
}

func TestFakeWaylandConnectionErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		fail  func(*wlConn) // no socket at all if nil
		cause string
	}{
		"no socket": {nil, "no such file or directory"},
		"dropped":   {func(w *wlConn) { w.c.Close() }, "EOF"},
		"protocol error": {func(w *wlConn) {
			w.request(wlDisplayID, 0, append(u32s(1, 7), wlEncodeString("bad request")...))
		}, "protocol error (code 7): bad request"},
		"message size": {func(w *wlConn) { w.c.Write(u32s(wlDisplayID, 0)) }, "invalid message size 0"},
	} {
		t.Run(name, func(t *testing.T) {
			(&fakeWayland{fail: tc.fail}).start(t)
			if tc.fail == nil {
				t.Setenv("WAYLAND_DISPLAY", filepath.Join(t.TempDir(), "missing"))
			}
			for call, run := range ioCalls {
				within(t, 3*time.Second, call, func() {
					err := run(context.Background())
					if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), tc.cause) {
						t.Errorf("%s = %v, want ErrUnavailable with %q", call, err, tc.cause)
					}
				})
			}
		})
	}
}

func TestFakeWaylandReadNothingSent(t *testing.T) {
	for name, tc := range map[string]struct {
		before func(*wlConn) // runs before the pipe is closed
		want   error
	}{
		"connection works": {func(*wlConn) {}, ErrNoData},
		"dropped":          {func(w *wlConn) { w.c.Close() }, ErrUnavailable},
		"protocol error":   {func(w *wlConn) { w.request(wlDisplayID, 0, u32s(1, 7)) }, ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeWayland{mimes: []string{"UTF8_STRING"}}
			f.receive = func(p *os.File) {
				tc.before((<-f.devices).w)
				p.Close()
			}
			f.start(t)
			within(t, 3*time.Second, "Read", func() {
				if b, err := Read(context.Background(), FmtText); b != nil || !errors.Is(err, tc.want) {
					t.Errorf("Read = (%q, %v), want (nil, %v)", b, err, tc.want)
				}
			})
		})
	}
}

// The content announced before the device ended can still be read.
func TestFakeWaylandReadFinishedDevice(t *testing.T) {
	f := &fakeWayland{mimes: []string{"UTF8_STRING", x11SensitiveTarget}, finished: true, receive: content("text")}
	f.start(t)
	if b, err := Read(t.Context(), FmtText); err != nil || string(b) != "text" {
		t.Errorf("Read = %q, %v, want the text", b, err)
	}
	if secret, err := Sensitive(t.Context()); err != nil || !secret {
		t.Errorf("Sensitive = %v, %v, want true", secret, err)
	}
}

// TestFakeWaylandFormatNames checks that names without a slash are kept, unlike on X11.
func TestFakeWaylandFormatNames(t *testing.T) {
	f := &fakeWayland{mimes: []string{"STRING", "image/png", "text/uri-list", x11SensitiveTarget}}
	f.start(t)
	want := []Format{FmtText, FmtImage, FmtFiles, Register(x11SensitiveTarget)}
	if fs := enumerateFormats(t.Context(), selClipboard); !slices.Equal(fs, want) {
		t.Errorf("formats = %v, want %v", fs, want)
	}
}

func TestFakeWaylandUnsupportedPrimary(t *testing.T) {
	(&fakeWayland{manager: "zwlr_data_control_manager_v1"}).start(t)
	ctx := context.Background()
	_, readErr := Read(ctx, FmtText, FromPrimary())
	_, writeErr := Write(ctx, FmtText, []byte("x"), FromPrimary())
	_, sensitiveErr := Sensitive(ctx, FromPrimary())
	for _, err := range []error{readErr, writeErr, sensitiveErr} {
		if !errors.Is(err, ErrUnsupported) || errors.Is(err, ErrUnavailable) {
			t.Errorf("got %v, want only ErrUnsupported", err)
		}
	}
}

func TestIOErrorCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ioError(ctx, io.EOF); err != context.Canceled {
		t.Errorf("ioError = %v, want context.Canceled", err)
	}
}

// Canceled during the confirmation or right after, Write must fail or keep the clipboard.
func TestFakeWaylandCancelAroundWrite(t *testing.T) {
	cancels := make(chan context.CancelFunc, 1)
	f := &fakeWayland{beforeOK: func(*wlConn, uint32) { go (<-cancels)() }}
	f.start(t)
	for i := range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		if i%2 == 0 {
			cancels <- cancel
		} else {
			cancels <- func() {}
		}
		changed, err := Write(ctx, FmtText, []byte("mine"))
		cancel()
		<-f.devices
		src := <-f.sources
		if err != nil {
			if i%2 != 0 || !errors.Is(err, context.Canceled) {
				t.Fatalf("Write %d = %v", i, err)
			}
			continue
		}
		time.Sleep(time.Millisecond) // time for a late hook to do damage
		within(t, 3*time.Second, "paste", func() {
			if b, err := io.ReadAll(src.paste(t)); string(b) != "mine" || err != nil {
				t.Errorf("paste %d = (%q, %v), want mine", i, b, err)
			}
		})
		src.w.request(src.id, srcEvtCancelled, nil)
		within(t, 3*time.Second, "overwrite signal", func() { <-changed })
	}
}

func TestFakeWaylandSilentCompositor(t *testing.T) {
	for _, syncs := range []int{-1, 1} {
		f := &fakeWayland{syncs: syncs}
		f.start(t)
		for name, call := range map[string]func(context.Context) error{
			"Read":      func(ctx context.Context) error { _, err := Read(ctx, FmtText); return err },
			"Sensitive": func(ctx context.Context) error { _, err := Sensitive(ctx); return err },
			"Write":     func(ctx context.Context) error { _, err := Write(ctx, FmtText, []byte("x")); return err },
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			within(t, 3*time.Second, name, func() {
				if err := call(ctx); !errors.Is(err, ErrUnavailable) {
					t.Errorf("%s after %d syncs = %v, want ErrUnavailable", name, syncs, err)
				}
			})
		}
		shortCeiling(t, 50*time.Millisecond)
		within(t, 3*time.Second, "Formats", func() { Formats(context.Background()) })
		within(t, 3*time.Second, "Watch", func() {
			if d, ok := <-Watch(context.Background(), FmtText); ok {
				t.Errorf("Watch delivered %q", d.Bytes)
			}
		})
		if syncs < 0 {
			within(t, 3*time.Second, "Init probe", func() {
				if wlAvailable() {
					t.Error("wlAvailable = true for a silent compositor")
				}
			})
		}
	}
}

// The deadline of the handshake must not stay on the connection that serves pastes.
func TestFakeWaylandOwnershipOutlivesDeadline(t *testing.T) {
	f := &fakeWayland{}
	f.start(t)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	changed, err := Write(ctx, FmtText, []byte("mine"))
	if err != nil {
		t.Fatal(err)
	}
	src := <-f.sources
	<-ctx.Done()
	select {
	case <-changed:
		t.Fatal("ownership lost at the deadline")
	case <-time.After(100 * time.Millisecond):
	}
	within(t, 3*time.Second, "paste", func() {
		if b, err := io.ReadAll(src.paste(t)); string(b) != "mine" || err != nil {
			t.Errorf("paste = (%q, %v), want mine", b, err)
		}
	})
	src.w.request(src.id, srcEvtCancelled, nil)
	within(t, 3*time.Second, "overwrite signal", func() { <-changed })
}

// A paste before the confirmation must neither hold up Write nor get lost.
func TestFakeWaylandEarlyPaste(t *testing.T) {
	pastes := make(chan *os.File, 2)
	f := &fakeWayland{beforeOK: func(w *wlConn, source uint32) {
		pastes <- fakeObject{w, source}.paste(t)
		pastes <- fakeObject{w, source}.paste(t)
	}}
	f.start(t)

	var changed <-chan struct{}
	within(t, 3*time.Second, "Write", func() {
		var err error
		if changed, err = Write(context.Background(), FmtText, bigPaste); err != nil {
			t.Error(err)
		}
	})
	within(t, 3*time.Second, "pastes", func() {
		for range 2 {
			if b, _ := io.ReadAll(<-pastes); !bytes.Equal(b, bigPaste) {
				t.Errorf("paste got %d bytes, want %d", len(b), len(bigPaste))
			}
		}
	})
	src := <-f.sources
	src.w.request(src.id, srcEvtCancelled, nil)
	within(t, 3*time.Second, "overwrite signal", func() { <-changed })
}

var bigPaste = bytes.Repeat([]byte("x"), 1<<20) // more than a pipe holds

func writeBig(t *testing.T) <-chan struct{} {
	t.Helper()
	changed, err := Write(context.Background(), FmtText, bigPaste)
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

// wantPaste reads the rest of a paste and closes it.
func wantPaste(t *testing.T, r *os.File, want []byte) {
	t.Helper()
	defer r.Close()
	within(t, 3*time.Second, "paste", func() {
		if b, err := io.ReadAll(r); !bytes.Equal(b, want) || err != nil {
			t.Errorf("paste got %d bytes and %v, want %d", len(b), err, len(want))
		}
	})
}

// wantSignal waits for the value on the channel of a write.
func wantSignal(t *testing.T, changed <-chan struct{}) {
	t.Helper()
	within(t, 3*time.Second, "overwrite signal", func() {
		if _, ok := <-changed; !ok {
			t.Error("channel closed without a value")
		}
	})
}

func wantClosed(t *testing.T, changed <-chan struct{}) {
	t.Helper()
	within(t, 3*time.Second, "close of the channel", func() {
		if _, ok := <-changed; ok {
			t.Error("second value on the channel")
		}
	})
}

func openFds(t *testing.T) int {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(fds)
}

func TestFakeWaylandStuckPaste(t *testing.T) {
	for _, end := range []struct {
		name string
		run  func(src fakeObject)
	}{
		{"cancelled", func(src fakeObject) { src.w.request(src.id, srcEvtCancelled, nil) }},
		{"connection lost", func(src fakeObject) { src.w.c.Close() }},
	} {
		t.Run(end.name, func(t *testing.T) {
			setStallTimeout(t, 100*time.Millisecond)
			f := &fakeWayland{}
			f.start(t)
			// The garbage collector would close a forgotten connection.
			defer debug.SetGCPercent(debug.SetGCPercent(-1))
			fds, goroutines := openFds(t), runtime.NumGoroutine()

			changed := writeBig(t)
			src := <-f.sources
			stuck := src.paste(t)
			wantPaste(t, src.paste(t), bigPaste)
			wantPaste(t, src.pasteAs(t, "image/png"), nil) // not offered

			// Longer than the limit, which must not count yet.
			time.Sleep(300 * time.Millisecond)
			wantPaste(t, stuck, bigPaste)

			stuck = src.paste(t)
			time.Sleep(50 * time.Millisecond) // fills the pipe, so the write is blocked
			end.run(src)
			wantSignal(t, changed)
			wantClosed(t, changed)
			if b, _ := io.ReadAll(stuck); len(b) >= len(bigPaste) {
				t.Error("the paste was not dropped")
			}

			stuck.Close()
			for deadline := time.Now().Add(3 * time.Second); openFds(t) > fds || runtime.NumGoroutine() > goroutines; {
				if time.Now().After(deadline) {
					t.Fatalf("%d fds and %d goroutines, want %d and %d", openFds(t), runtime.NumGoroutine(), fds, goroutines)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// The limit is long here, so the signal cannot come from a dropped paste.
func TestFakeWaylandPasteOutlivesOverwrite(t *testing.T) {
	setStallTimeout(t, time.Minute)
	f := &fakeWayland{}
	f.start(t)

	changed := writeBig(t)
	src := <-f.sources
	running := src.paste(t)
	io.ReadFull(running, make([]byte, 1))
	pending := src.paste(t) // may not have started when the content is replaced
	src.w.request(src.id, srcEvtCancelled, nil)
	wantSignal(t, changed)
	wantPaste(t, running, bigPaste[1:])
	select {
	case <-changed:
		t.Error("channel closed before the last paste was finished")
	case <-time.After(20 * time.Millisecond):
	}
	wantPaste(t, pending, bigPaste)
	wantClosed(t, changed)
}

func TestFakeWaylandSlowPasteAfterOverwrite(t *testing.T) {
	const stall = 500 * time.Millisecond
	setStallTimeout(t, stall)
	f := &fakeWayland{}
	f.start(t)

	changed := writeBig(t)
	src := <-f.sources
	r := src.paste(t)
	src.w.request(src.id, srcEvtCancelled, nil)
	wantSignal(t, changed)
	var got int
	for start := time.Now(); time.Since(start) < 2*stall; time.Sleep(stall / 20) {
		n, _ := io.ReadFull(r, make([]byte, 4096))
		got += n
	}
	wantPaste(t, r, bigPaste[got:])
	wantClosed(t, changed)
}

// Deadlines do not work on a regular file.
func TestFakeWaylandPasteToFile(t *testing.T) {
	f := &fakeWayland{}
	f.start(t)

	changed := writeBig(t)
	src := <-f.sources
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	src.w.requestFd(src.id, srcEvtSend, wlEncodeString("UTF8_STRING"), int(out.Fd()))
	src.w.request(src.id, srcEvtCancelled, nil)
	wantSignal(t, changed)
	wantClosed(t, changed)
	out.Seek(0, io.SeekStart) // shared with the written fd
	wantPaste(t, out, bigPaste)
}

func TestFakeWaylandEarlyCancelled(t *testing.T) {
	f := &fakeWayland{beforeOK: func(w *wlConn, source uint32) { w.request(source, srcEvtCancelled, nil) }}
	f.start(t)

	changed, err := Write(context.Background(), FmtText, []byte("mine"))
	if err != nil {
		t.Fatal(err)
	}
	within(t, 3*time.Second, "overwrite signal", func() { <-changed })
}

func TestFakeWaylandWatchBaseline(t *testing.T) {
	answers := make(chan string, 3)
	answers <- "old"
	answers <- "old"
	answers <- "new"
	f := &fakeWayland{mimes: []string{"UTF8_STRING"}, receive: func(p *os.File) { content(<-answers)(p) }}
	f.start(t)

	ch := startWatch(t, FmtText)
	dev := <-f.devices
	dev.offer("UTF8_STRING")
	dev.offer("UTF8_STRING")
	within(t, 3*time.Second, "delivery", func() {
		if d := <-ch; string(d.Bytes) != "new" {
			t.Errorf("first delivery = %q, want new", d.Bytes)
		}
	})
}

func TestFakeWaylandWatchStuckOwner(t *testing.T) {
	const ceiling = 500 * time.Millisecond
	shortCeiling(t, ceiling)
	reconnectEvery(t, 20*time.Millisecond)
	stalled := make(chan struct{}, 1)
	answers := make(chan func(*os.File), 4)
	f := &fakeWayland{mimes: []string{"UTF8_STRING"}, receive: func(p *os.File) { (<-answers)(p) }}
	f.start(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var ch <-chan Data
	answers <- stall(t, stalled) // the content present at the start
	within(t, 3*time.Second, "Watch setup", func() { ch = Watch(ctx, FmtText) })
	dev := <-f.devices
	<-stalled

	time.Sleep(ceiling + 100*time.Millisecond) // idle for longer than the ceiling

	next := func(want string) {
		t.Helper()
		within(t, 3*time.Second, "delivery of "+want, func() {
			if d, ok := <-ch; !ok || string(d.Bytes) != want {
				t.Errorf("Watch delivered (%q, %v), want %q", d.Bytes, ok, want)
			}
		})
	}
	answers <- content("one")
	dev.offer("UTF8_STRING")
	next("one")

	answers <- stall(t, stalled)
	dev.offer("UTF8_STRING")
	answers <- content("two")
	next("two")

	cancel()
	within(t, 3*time.Second, "Watch after cancel", func() {
		for range ch {
		}
	})
}

func TestFakeWaylandWatchCancelStuckFetch(t *testing.T) {
	stalled := make(chan struct{}, 1)
	f := &fakeWayland{receive: stall(t, stalled)}
	f.start(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := Watch(ctx, FmtText)
	(<-f.devices).offer("UTF8_STRING")
	within(t, 3*time.Second, "paste request", func() { <-stalled })
	cancel()
	// Well below ioIdleTimeout, so only the cancel can end it.
	within(t, time.Second, "canceled Watch", func() {
		if d, ok := <-ch; ok {
			t.Errorf("Watch delivered %q", d.Bytes)
		}
	})
}
