//go:build linux && !android

package clipx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	x11wire "golang.design/x/x11"
)

// timed fails the test if fn takes less than low or more than high.
func timed(t *testing.T, low, high time.Duration, fn func()) {
	t.Helper()
	start := time.Now()
	within(t, high, "call", fn)
	if took := time.Since(start); took < low {
		t.Errorf("ended after %v, want at least %v", took, low)
	}
}

// The limits are variables only so that tests can shorten them.
func TestTimeLimits(t *testing.T) {
	for _, l := range []struct {
		name      string
		got, want time.Duration
	}{
		{"ioIdleTimeout", ioIdleTimeout, 2 * time.Second},
		{"ioTotalTimeout", ioTotalTimeout, 10 * time.Second},
		{"pasteStallTimeout", pasteStallTimeout, 5 * time.Second},
		{"sensitiveTimeout", sensitiveTimeout, time.Second},
		{"wlReconnectInterval", wlReconnectInterval, time.Second},
		{"watchInterval", watchInterval, 250 * time.Millisecond},
	} {
		if l.got != l.want {
			t.Errorf("%s = %v, want %v", l.name, l.got, l.want)
		}
	}
}

// TestDeadlineBoundsTheRead checks a caller's deadline actually shortens the
// wire wait rather than being ignored in favor of the package ceiling.
//
// This is a unit test on the deadline calculation. TestStalledRead and
// TestTricklingOwnerHitsTotal do end-to-end reads from an uncooperative owner.
func TestDeadlineBoundsTheRead(t *testing.T) {
	ceiling := time.Now().Add(ioTotalTimeout)

	// A deadline sooner than the ceiling wins: that is the point of taking a
	// context, and before this the ceiling was the only answer available.
	soon := time.Now().Add(200 * time.Millisecond)
	ctx, cancel := context.WithDeadline(context.Background(), soon)
	defer cancel()
	if got := ioDeadline(ctx); !got.Equal(soon) {
		t.Fatalf("ioDeadline with a 200ms deadline = %v, want the caller's %v", got, soon)
	}

	// A deadline beyond the ceiling does not extend it: a caller cannot ask this
	// package to sit on a wire read for an hour.
	far, cancelFar := context.WithDeadline(context.Background(), time.Now().Add(time.Hour))
	defer cancelFar()
	if got := ioDeadline(far); got.After(ceiling.Add(time.Second)) {
		t.Fatalf("ioDeadline with an hour-long deadline = %v, want it capped near %v", got, ceiling)
	}

	// No deadline at all keeps the previous behavior.
	if got := ioDeadline(context.Background()); got.Before(time.Now().Add(ioTotalTimeout / 2)) {
		t.Fatalf("ioDeadline without a deadline = %v, want about %v out", got, ioTotalTimeout)
	}
}

// Progress right around a cancel must not give the I/O more time.
func TestIOLimitProgressAfterCancel(t *testing.T) {
	for range 100 {
		ctx, cancel := context.WithCancel(context.Background())
		l := newIOLimit(ctx, time.Minute, time.Now().Add(time.Hour))
		expired := make(chan struct{})
		var last time.Time
		l.attach(func(d time.Time) error {
			if last = d; !d.After(time.Now()) {
				close(expired)
			}
			return nil
		})
		go cancel()
		for range 10 {
			l.progress()
		}
		<-expired
		l.progress()
		l.mu.Lock()
		if last.After(time.Now()) {
			t.Fatal("progress after the cancel moved the deadline")
		}
		l.mu.Unlock()
		if l.clear() == nil {
			t.Fatal("clear after the cancel succeeded")
		}
		ctx, cancel = context.WithCancel(context.Background())
		cancel()
		<-ctx.Done()
		l = newIOLimit(ctx, time.Minute, time.Now().Add(time.Hour))
		waitFor(t, "end of the limit", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.over })
		l.attach(func(d time.Time) error { last = d; return nil })
		if last.After(time.Now()) {
			t.Fatal("a connection opened after the cancel got a later deadline")
		}
	}
}

// slowOwners are pastes that arrive in pieces, one every pace, n in all or
// too many to finish if n is 0. Each start returns the content.
var slowOwners = map[string]func(t *testing.T, n int, pace time.Duration) string{
	"X11 chunks": func(t *testing.T, n int, pace time.Duration) string {
		i := 0
		f := &fakeX11{chunk: func() []byte {
			time.Sleep(pace)
			if i++; n > 0 && i > n {
				return []byte{}
			}
			return []byte("piece")
		}}
		f.start(t)
		return strings.Repeat("piece", n)
	},
	"X11 one reply": func(t *testing.T, n int, pace time.Duration) string {
		if n == 0 {
			n = 1000
		}
		text := strings.Repeat("abcd", n)
		f := &fakeX11{write: func(c net.Conn, p []byte) {
			c.Write(p[:32])
			for rest := p[32:]; len(rest) > 0; rest = rest[4:] {
				time.Sleep(pace)
				if _, err := c.Write(rest[:4]); err != nil {
					return
				}
			}
		}}
		f.copy.Store(&fakeCopy{1, text, plainTargets})
		f.start(t)
		return text
	},
	"Wayland": func(t *testing.T, n int, pace time.Duration) string {
		f := &fakeWayland{mimes: []string{"UTF8_STRING"}, receive: func(p *os.File) {
			go func() {
				defer p.Close()
				for i := 0; n == 0 || i < n; i++ {
					time.Sleep(pace)
					if _, err := p.WriteString("piece"); err != nil {
						return
					}
				}
			}()
		}}
		f.start(t)
		return strings.Repeat("piece", n)
	},
}

func TestSlowSteadyRead(t *testing.T) {
	for name, start := range slowOwners {
		t.Run(name, func(t *testing.T) {
			const idle = 300 * time.Millisecond
			shortLimits(t, idle, time.Minute)
			want := start(t, 16, 25*time.Millisecond) // 400ms in all
			timed(t, idle*5/4, 20*time.Second, func() {
				got, err := Read(context.Background(), FmtText)
				incrCompare(t, got, err, []byte(want))
			})
		})
	}
}

// Once cleared, neither progress nor a cancel may touch the connection that serves pastes.
func TestIOLimitCleared(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	l := newIOLimit(ctx, time.Minute, time.Now().Add(time.Hour))
	var last time.Time
	l.attach(func(d time.Time) error { last = d; return nil })
	if err := l.clear(); err != nil {
		t.Fatal(err)
	}
	l.progress()
	cancel()
	time.Sleep(10 * time.Millisecond)
	if !last.IsZero() {
		t.Errorf("deadline = %v after the limit was cleared, want none", last)
	}
}

func TestTricklingOwnerHitsTotal(t *testing.T) {
	const total = 150 * time.Millisecond
	for name, start := range slowOwners {
		for _, by := range endings {
			t.Run(name+"/"+by, func(t *testing.T) {
				start(t, 0, 10*time.Millisecond)
				timed(t, total, 2*time.Second, func() {
					ctx, want := endAfter(t, by, total, func() { shortLimits(t, time.Minute, total) })
					if b, err := Read(ctx, FmtText); b != nil || !errors.Is(err, want) {
						t.Errorf("Read = %d bytes, %v, want nothing and %v", len(b), err, want)
					}
				})
			})
		}
	}
}

// TestFakeX11LateOwner has the owner and then the server answer just in time.
func TestFakeX11LateOwner(t *testing.T) {
	const idle, late = 600 * time.Millisecond, 350 * time.Millisecond
	shortLimits(t, idle, time.Minute)
	f := &fakeX11{
		fault: func(string) string { time.Sleep(late); return "" },
		write: func(c net.Conn, p []byte) { time.Sleep(late); c.Write(p) },
	}
	f.start(t)
	got, err := Read(context.Background(), FmtText)
	incrCompare(t, got, err, []byte("old"))
}

// A stall ends the read at the idle limit, at the start as well as halfway.
func TestStalledRead(t *testing.T) {
	const idle = 100 * time.Millisecond
	hang := func(string) string { return "hang" }
	sent := 0
	for name, start := range map[string]func(t *testing.T){
		"X11, no answer":                   func(t *testing.T) { (&fakeX11{fault: hang}).start(t) },
		"X11, no answer, unrelated events": func(t *testing.T) { (&fakeX11{fault: hang, noise: true}).start(t) },
		"X11, no reply, unrelated events": func(t *testing.T) {
			(&fakeX11{mute: func(op byte) bool { return op == 23 }, noise: true}).start(t) // GetSelectionOwner
		},
		"X11, chunk missing": func(t *testing.T) {
			(&fakeX11{chunk: func() []byte {
				if sent++; sent > 2 {
					return nil
				}
				return []byte("piece")
			}}).start(t)
		},
		"X11, half a reply": func(t *testing.T) {
			f := &fakeX11{write: func(c net.Conn, p []byte) { c.Write(p[:len(p)-1]) }}
			f.start(t)
		},
		"Wayland, half the content": func(t *testing.T) {
			(&fakeWayland{mimes: []string{"UTF8_STRING"}, receive: stall(t, make(chan struct{}, 1))}).start(t)
		},
		"Wayland, no content": func(t *testing.T) {
			(&fakeWayland{mimes: []string{"UTF8_STRING"}, receive: func(p *os.File) {
				t.Cleanup(func() { p.Close() })
			}}).start(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			shortLimits(t, idle, time.Minute)
			start(t)
			timed(t, idle, 3*time.Second, func() {
				if b, err := Read(context.Background(), FmtText); b != nil || !errors.Is(err, ErrUnavailable) {
					t.Errorf("Read = %q, %v, want nothing and ErrUnavailable", b, err)
				}
			})
		})
	}
}

// ioCalls are the calls that hold the package lock and report an error.
var ioCalls = map[string]func(context.Context) error{
	"Read":      func(ctx context.Context) error { _, err := Read(ctx, FmtText); return err },
	"Write":     func(ctx context.Context) error { _, err := Write(ctx, FmtText, []byte("x")); return err },
	"Sensitive": func(ctx context.Context) error { _, err := Sensitive(ctx); return err },
	"Formats":   func(ctx context.Context) error { _, err := Formats(ctx); return err },
}

// endings are the ways in which endAfter stops a call.
var endings = []string{"limit", "ctx deadline", "cancel"}

// endAfter returns a ctx for a call that has to end after d, and its error.
func endAfter(t *testing.T, by string, d time.Duration, shorten func()) (ctx context.Context, want error) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	want = ErrUnavailable
	switch by {
	case "limit":
		shorten()
	case "ctx deadline":
		ctx, cancel = context.WithTimeout(ctx, d)
		t.Cleanup(cancel)
	case "cancel":
		time.AfterFunc(d, cancel)
		want = context.Canceled
	}
	return ctx, want
}

// interrupt ends every call by the idle limit, a ctx deadline and a cancel.
func interrupt(t *testing.T) {
	const wait = 30 * time.Millisecond
	for name, call := range ioCalls {
		for _, by := range endings {
			t.Run(name+"/"+by, func(t *testing.T) {
				timed(t, wait, 1500*time.Millisecond, func() {
					ctx, want := endAfter(t, by, wait, func() { shortLimits(t, wait, time.Minute) })
					if err := call(ctx); !errors.Is(err, want) {
						t.Errorf("%s = %v, want %v", name, err, want)
					}
				})
			})
		}
	}
}

// TestFakeX11Interrupted has the server stop answering at each kind of request.
func TestFakeX11Interrupted(t *testing.T) {
	for name, opcode := range map[string]byte{"setup": 0, "window": 43, "atom": 16, "owner": 23} {
		t.Run(name, func(t *testing.T) {
			(&fakeX11{mute: func(op byte) bool { return op == opcode }}).start(t)
			interrupt(t)
		})
	}
}

// A listener with a full queue leaves new connections without an answer.
func TestFakeX11InterruptedConnect(t *testing.T) {
	(&fakeX11{}).start(t) // selects the X11 backend
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	port := sa.(*syscall.SockaddrInet4).Port
	for full := false; !full; {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 100*time.Millisecond)
		if full = err != nil; !full {
			t.Cleanup(func() { c.Close() })
		}
	}
	t.Setenv("DISPLAY", "127.0.0.1:"+strconv.Itoa(port-6000))
	interrupt(t)
}

// TestFakeX11InterruptedWithoutCookie has a server refuse the cookie and then not
// answer the second attempt without one.
func TestFakeX11InterruptedWithoutCookie(t *testing.T) {
	(&fakeX11{}).start(t) // selects the X11 backend
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var refused atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				hdr := make([]byte, 12)
				if _, err := io.ReadFull(c, hdr); err != nil {
					return
				}
				if hdr[6] > 0 { // the length of the authorization name
					refused.Add(1)
					return
				}
				io.Copy(io.Discard, c)
			}()
		}
	}()
	entry := []byte{0xff, 0xff, 0, 0, 0, 0} // any host and display
	for _, field := range []string{x11wire.MITCookie, "0123456789abcdef"} {
		entry = append(append(entry, 0, byte(len(field))), field...)
	}
	path := filepath.Join(t.TempDir(), "xauth")
	if err := os.WriteFile(path, entry, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XAUTHORITY", path)
	t.Setenv("DISPLAY", "127.0.0.1:"+strconv.Itoa(l.Addr().(*net.TCPAddr).Port-6000))
	interrupt(t)
	if want := int32(len(ioCalls) * len(endings)); refused.Load() != want {
		t.Errorf("%d cookies refused, want one for each of the %d calls", refused.Load(), want)
	}
}

// A call that waits for a stuck one ends with its own ctx.
func TestWaitForOtherCall(t *testing.T) {
	(&fakeX11{mute: func(op byte) bool { return op == 0 }}).start(t)
	stuckCtx, end := context.WithCancel(context.Background())
	stuck := make(chan struct{})
	go func() {
		defer close(stuck)
		Read(stuckCtx, FmtText)
	}()
	defer func() { end(); <-stuck }()
	waitFor(t, "the stuck call", func() bool { return len(lock) == 1 })
	for name, call := range ioCalls {
		for _, by := range []string{"ctx deadline", "cancel"} {
			ctx, want := endAfter(t, by, 30*time.Millisecond, nil)
			within(t, time.Second, name, func() {
				if err := call(ctx); !errors.Is(err, want) {
					t.Errorf("%s, %s = %v, want %v", name, by, err, want)
				}
			})
		}
	}
	select {
	case <-stuck:
		t.Error("the stuck call ended too early")
	default:
	}
}

func TestFakeX11SilentServerWatch(t *testing.T) {
	shortLimits(t, 50*time.Millisecond, time.Minute)
	(&fakeX11{mute: func(op byte) bool { return op == 0 }}).start(t)
	startWatch(t, FmtText)
}

// Init keeps its answer, so it waits up to the total for a server that is still starting.
func TestInitSlowServer(t *testing.T) {
	const late = 100 * time.Millisecond
	backends := map[string]func(t *testing.T, answers bool){
		"X11": func(t *testing.T, answers bool) {
			t.Setenv("WAYLAND_DISPLAY", "")
			(&fakeX11{mute: func(byte) bool { time.Sleep(late); return !answers }}).start(t)
		},
		"Wayland": func(t *testing.T, answers bool) {
			f := &fakeWayland{delay: late}
			if !answers {
				f.syncs = -1
			}
			f.start(t)
			useWayland = false // restored by start
			t.Setenv("DISPLAY", "")
		},
	}
	for name, start := range backends {
		t.Run(name+"/late", func(t *testing.T) {
			shortLimits(t, late/4, time.Minute)
			start(t, true)
			timed(t, late, 5*time.Second, func() {
				if err := initialize(); err != nil || useWayland != (name == "Wayland") {
					t.Errorf("initialize = %v, Wayland %v", err, useWayland)
				}
			})
			// Other calls keep the limit without progress.
			within(t, 5*time.Second, "Read", func() {
				if _, err := Read(context.Background(), FmtText); !errors.Is(err, ErrUnavailable) {
					t.Errorf("Read = %v, want ErrUnavailable", err)
				}
			})
		})
		t.Run(name+"/silent", func(t *testing.T) {
			const total = 150 * time.Millisecond
			shortLimits(t, total/5, total)
			start(t, false)
			timed(t, total, 5*time.Second, func() {
				if err := initialize(); !errors.Is(err, ErrUnavailable) {
					t.Errorf("initialize = %v, want ErrUnavailable", err)
				}
			})
		})
	}
}

// hookCtx counts the hooks that wait for its end.
type hookCtx struct {
	context.Context
	total, waiting atomic.Int32
}

func (c *hookCtx) Done() <-chan struct{} { return make(chan struct{}) }

// AfterFunc is what context.AfterFunc calls if a ctx has it.
func (c *hookCtx) AfterFunc(func()) func() bool {
	c.total.Add(1)
	c.waiting.Add(1)
	return sync.OnceValue(func() bool { c.waiting.Add(-1); return true })
}

// TestNoHookLeftOnContext checks that a long-lived ctx does not collect the
// hooks, and with them the connections, of finished calls.
func TestNoHookLeftOnContext(t *testing.T) {
	shortLimits(t, 500*time.Millisecond, time.Minute)
	for name, start := range map[string]func(t *testing.T) (fails bool){
		"X11": func(t *testing.T) bool { (&fakeX11{}).start(t); return false },
		"X11, no connection": func(t *testing.T) bool {
			(&fakeX11{}).start(t)
			t.Setenv("DISPLAY", "127.0.0.1:-6000") // port 0
			return true
		},
		"Wayland": func(t *testing.T) bool {
			(&fakeWayland{mimes: []string{"UTF8_STRING"}, receive: content("text")}).start(t)
			return false
		},
	} {
		t.Run(name, func(t *testing.T) {
			for call, fn := range ioCalls {
				fails := start(t) // a Write leaves no text for a later Read
				ctx := &hookCtx{Context: context.Background()}
				if err := fn(ctx); (err != nil) != fails {
					t.Errorf("%s = %v", call, err)
				}
				if ctx.total.Load() == 0 || ctx.waiting.Load() != 0 {
					t.Errorf("%s left %d of %d hooks", call, ctx.waiting.Load(), ctx.total.Load())
				}
			}
		})
	}
}

// TestFakeX11ServerStopsReading blocks the writes themselves, which a pipe does at once.
func TestFakeX11ServerStopsReading(t *testing.T) {
	for name, write := range map[string]func(*x11conn) error{
		"setup":   func(x *x11conn) error { _, _, err := x11Handshake(x.c, "", nil); return err },
		"request": func(x *x11conn) error { _, err := x.intern("x"); return err },
	} {
		for _, canceled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%v", name, canceled), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if canceled {
					time.AfterFunc(50*time.Millisecond, cancel)
				} else {
					shortLimits(t, 50*time.Millisecond, time.Minute)
				}
				client, server := net.Pipe()
				defer server.Close()
				x := &x11conn{c: client, r: bufio.NewReader(client), limit: newIOLimit(ctx, ioIdleTimeout, ioDeadline(ctx))}
				x.limit.attach(client.SetDeadline)
				defer x.Close()
				within(t, time.Second, "write", func() {
					if err := write(x); !errors.Is(err, os.ErrDeadlineExceeded) {
						t.Errorf("write = %v, want a timeout", err)
					}
				})
			})
		}
	}
}

// serveOnPipe serves data to a paste request from the returned server end.
func serveOnPipe(t *testing.T, stall time.Duration, maxData int, data []byte) (server net.Conn, done chan struct{}) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { client.Close(); server.Close() })
	x := &x11conn{c: client, r: bufio.NewReader(client), stall: stall, maxData: maxData,
		transfers: map[x11Property]*x11Transfer{}}
	done = make(chan struct{}, 1)
	go x.serveSelection(1, 2, []x11Target{{3, data}}, done)
	request := make([]byte, 32)
	request[0] = x11wire.EventSelectionRequest
	for i, v := range []uint32{0, 0, 100, 1, 3, 4} { // time, owner, requestor, selection, target, property
		binary.LittleEndian.PutUint32(request[4+4*i:], v)
	}
	if _, err := server.Write(request); err != nil {
		t.Fatal(err)
	}
	return server, done
}

func TestFakeX11ServeToStoppedServer(t *testing.T) {
	_, done := serveOnPipe(t, 50*time.Millisecond, 200_000, make([]byte, 200_000))
	fired(t, done, time.Second)
	closed(t, done, time.Second)
}

func TestFakeX11ServeToSlowServer(t *testing.T) {
	const stall = 400 * time.Millisecond
	data := incrData(100_000)
	server, done := serveOnPipe(t, stall, len(data), data)
	timed(t, stall*5/4, 20*time.Second, func() {
		got := make([]byte, 24+len(data)+44) // ChangeProperty and SendEvent
		for rest := got; len(rest) > 0; {
			n, err := server.Read(rest[:min(len(rest), 4<<10)])
			if err != nil {
				t.Errorf("%v with %d bytes left", err, len(rest))
				return
			}
			rest = rest[n:]
			time.Sleep(20 * time.Millisecond)
		}
		if !bytes.Equal(got[24:24+len(data)], data) {
			t.Error("the content differs")
		}
	})
	select {
	case <-done:
		t.Error("ownership lost after a slow paste")
	default:
	}
}

// TestFakeX11NoNewPasteAfterOverwrite forges a request after the content was
// replaced, while a large paste of it is still running.
func TestFakeX11NoNewPasteAfterOverwrite(t *testing.T) {
	server, done := serveOnPipe(t, time.Second, 4, []byte("password"))
	event := func(code byte, seq uint16, fields ...uint32) {
		t.Helper()
		b := make([]byte, 32)
		b[0] = code
		binary.LittleEndian.PutUint16(b[2:], seq)
		for i, v := range fields {
			binary.LittleEndian.PutUint32(b[4+4*i:], v)
		}
		if _, err := server.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	read := func(n int) []byte {
		t.Helper()
		b := make([]byte, n)
		server.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := io.ReadFull(server, b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	read(16 + 28 + 44)                               // ChangeWindowAttributes, ChangeProperty with INCR, SendEvent
	event(x11EventPropertyNotify, 2, 100, 4, 0, 0)   // the INCR property is written
	event(x11wire.EventSelectionClear, 3, 0, 100, 1) // another program copied
	fired(t, done, time.Second)
	event(x11wire.EventSelectionRequest, 3, 0, 0, 200, 1, 3, 4)
	server.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if n, _ := server.Read(make([]byte, 1)); n > 0 {
		t.Fatal("a request after the overwrite was answered")
	}

	for i, want := range []string{"pass", "word", ""} {
		event(x11EventPropertyNotify, uint16(3+i), 100, 4, 0, x11PropertyDeleted)
		if chunk := read(24 + len(want)); string(chunk[24:]) != want {
			t.Fatalf("chunk = %q, want %q", chunk[24:], want)
		}
		if want != "" {
			event(x11EventPropertyNotify, uint16(4+i), 100, 4, 0, 0)
		}
	}
	read(16 + 8) // ChangeWindowAttributes, GetSelectionOwner
	server.Close()
	closed(t, done, time.Second)
}

// TestFakeX11OwnershipOutlivesLimits checks that neither the limits nor the ctx of
// Write stay on the connection.
func TestFakeX11OwnershipOutlivesLimits(t *testing.T) {
	(&fakeX11{}).start(t)
	shortLimits(t, 200*time.Millisecond, 200*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changed, err := Write(ctx, FmtText, []byte("mine"))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-changed:
		t.Fatal("ownership ended with the limits of Write")
	case <-time.After(300 * time.Millisecond):
	}
}

// TestX11WriteOutlivesLimits is the same with a real server and a paste.
func TestX11WriteOutlivesLimits(t *testing.T) {
	x11Ready(t)
	shortLimits(t, 500*time.Millisecond, time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	want := incrData(1_000_000)
	changed, err := x11WriteAll(ctx, selClipboard, []x11Payload{{incrTarget, want}})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	select {
	case <-changed:
		t.Fatal("ownership ended with the limits of Write")
	default:
	}
	incrRead(t, selClipboard, want)
}

// An empty clipboard and an app that lists no formats are not errors.
func TestFormatsNothingListed(t *testing.T) {
	for name, start := range map[string]func(*testing.T){
		"X11, empty": func(t *testing.T) {
			f := &fakeX11{}
			f.start(t)
			f.setCopy(nil)
		},
		"X11, refuses TARGETS": func(t *testing.T) {
			(&fakeX11{fault: func(request string) string {
				if request == "TARGETS" {
					return "refuse"
				}
				return ""
			}}).start(t)
		},
		"Wayland, empty": func(t *testing.T) { (&fakeWayland{}).start(t) },
	} {
		t.Run(name, func(t *testing.T) {
			start(t)
			if fs, err := Formats(t.Context()); len(fs) != 0 || err != nil {
				t.Errorf("Formats = %v, %v, want nothing and no error", fs, err)
			}
		})
	}
}

func TestFakeX11TargetsError(t *testing.T) {
	var works atomic.Bool
	f := &fakeX11{fault: func(request string) string {
		if request == "name of image/png" && !works.Load() {
			return "drop"
		}
		return ""
	}}
	f.setCopy(&fakeCopy{1, "", []string{"UTF8_STRING", "bad", "image/png"}})
	f.start(t)
	if names, err := x11Targets(context.Background(), selClipboard); names != nil || !errors.Is(err, ErrUnavailable) {
		t.Errorf("targets with a lost connection = %v, %v, want ErrUnavailable", names, err)
	}
	works.Store(true)
	names, err := x11Targets(context.Background(), selClipboard)
	if err != nil || !slices.Equal(names, []string{"UTF8_STRING", "image/png"}) {
		t.Errorf("targets with a bad atom = %v, %v, want the other two", names, err)
	}
}

// A new connection can get window ids that are still in use.
func TestFakeX11WindowRefused(t *testing.T) {
	for refused, want := range map[int32]error{7: nil, 100: ErrUnavailable} {
		var windows atomic.Int32
		f := &fakeX11{fault: func(request string) string {
			if request == "CreateWindow" && windows.Add(1) <= refused {
				return "refuse"
			}
			return ""
		}}
		f.start(t)
		b, err := Read(context.Background(), FmtText)
		if !errors.Is(err, want) || want == nil && string(b) != "old" {
			t.Errorf("Read after %d refused windows = %q, %v, want error %v", refused, b, err, want)
		}
		if n := windows.Load(); n != 8 {
			t.Errorf("%d windows tried, want 8", n)
		}
	}
}
