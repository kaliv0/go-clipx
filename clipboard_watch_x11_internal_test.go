//go:build linux && !android

package clipx

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	x11wire "golang.design/x/x11"
)

// fakeCopy is what an app put on the clipboard.
type fakeCopy struct {
	owner   uint32 // window
	text    string
	targets []string // what the owner lists, "bad" is an atom without a name
}

var (
	plainTargets  = []string{"TARGETS", "UTF8_STRING"}
	markedTargets = []string{"TARGETS", "UTF8_STRING", x11SensitiveTarget}
)

// fakeX11 is an in-process X server, so these tests run without a display.
type fakeX11 struct {
	// fault is asked before each paste of a target and each lookup of an atom
	// name ("name of x"), and may answer refuse, hang or drop.
	fault func(request string) string
	mute  func(opcode byte) bool          // leaves requests without an answer, 0 is the connection setup
	noise bool                            // sends unrelated events instead of a missing answer
	chunk func() []byte                   // if set, the next chunk of a large (INCR) paste of text, nil to stall
	write func(c net.Conn, packet []byte) // sends the content, c.Write if not set

	conns atomic.Int32
	copy  atomic.Pointer[fakeCopy] // nil if nobody owns the clipboard
	reads atomic.Int32             // pastes of text
	asked sync.Map                 // names of the selections that were read
	mu    sync.Mutex
	atoms []string // the id is the index plus fakeAtomBase
}

const fakeAtomBase = 1000

func (f *fakeX11) start(t *testing.T) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	t.Setenv("DISPLAY", "127.0.0.1:"+strconv.Itoa(l.Addr().(*net.TCPAddr).Port-6000))
	t.Setenv("XAUTHORITY", filepath.Join(t.TempDir(), "none"))
	old := useWayland
	useWayland = false
	t.Cleanup(func() { useWayland = old })
	if f.fault == nil {
		f.fault = func(string) string { return "" }
	}
	if f.mute == nil {
		f.mute = func(byte) bool { return false }
	}
	if f.write == nil {
		f.write = func(c net.Conn, p []byte) { c.Write(p) }
	}
	if f.copy.Load() == nil {
		f.copy.Store(&fakeCopy{1, "old", plainTargets})
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			f.conns.Add(1)
			go f.serve(c)
		}
	}()
}

func (f *fakeX11) atom(name string) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := slices.Index(f.atoms, name)
	if i < 0 {
		i = len(f.atoms)
		f.atoms = append(f.atoms, name)
	}
	return uint32(fakeAtomBase + i)
}

func (f *fakeX11) name(atom uint32) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.atoms[atom-fakeAtomBase]
}

func (f *fakeX11) serve(c net.Conn) {
	defer c.Close()
	if _, err := io.ReadFull(c, make([]byte, 12)); err != nil {
		return
	}
	if f.mute(0) {
		io.Copy(io.Discard, c)
		return
	}
	setup := make([]byte, 8+36)
	setup[0] = 1
	binary.LittleEndian.PutUint16(setup[6:], 36/4)
	binary.LittleEndian.PutUint32(setup[8+4:], 0x200000) // id base
	binary.LittleEndian.PutUint32(setup[8+8:], 0x1fffff) // id mask
	c.Write(setup)

	var requestor, prop, target uint32 // of the last paste
	var typ uint32                     // its property
	var format byte
	var value []byte
	var seq uint16
	packet := func(kind byte, size int) []byte {
		b := make([]byte, size)
		b[0] = kind
		binary.LittleEndian.PutUint16(b[2:], seq)
		if kind == 1 {
			binary.LittleEndian.PutUint32(b[4:], uint32(size-32)/4)
		}
		return b
	}
	noAnswer := func() {
		unrelated := packet(x11EventPropertyNotify, 32) // of no window
		for f.noise {
			if _, err := c.Write(unrelated); err != nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	for {
		hdr := make([]byte, 4)
		if _, err := io.ReadFull(c, hdr); err != nil {
			return
		}
		body := make([]byte, int(binary.LittleEndian.Uint16(hdr[2:]))*4-4)
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}
		seq++
		if f.mute(hdr[0]) {
			noAnswer()
			continue
		}
		switch hdr[0] {
		case 16: // InternAtom
			p := packet(1, 32)
			binary.LittleEndian.PutUint32(p[8:], f.atom(string(body[4:4+binary.LittleEndian.Uint16(body)])))
			c.Write(p)
		case 17: // GetAtomName
			name := f.name(binary.LittleEndian.Uint32(body))
			action := f.fault("name of " + name)
			if name == "bad" {
				action = "refuse"
			}
			switch action {
			case "drop":
				return
			case "hang":
			case "refuse":
				p := packet(0, 32)
				p[1] = 5 // BadAtom
				c.Write(p)
			default:
				p := packet(1, 32+(len(name)+3)&^3)
				binary.LittleEndian.PutUint16(p[8:], uint16(len(name)))
				copy(p[32:], name)
				c.Write(p)
			}
		case 20: // GetProperty
			p := packet(1, 32+(len(value)+3)&^3)
			p[1] = format
			binary.LittleEndian.PutUint32(p[8:], typ)
			binary.LittleEndian.PutUint32(p[16:], uint32(len(value)*8/int(format)))
			copy(p[32:], value)
			f.write(c, p)
			if typ != f.atom("INCR") && (typ != target || f.chunk == nil || len(value) == 0) {
				continue
			}
			if value = f.chunk(); value != nil {
				typ, format = target, 8
				p := packet(x11EventPropertyNotify, 32)
				binary.LittleEndian.PutUint32(p[4:], requestor)
				binary.LittleEndian.PutUint32(p[8:], prop)
				c.Write(p)
			}
		case 22: // SetSelectionOwner
			f.copy.Store(&fakeCopy{binary.LittleEndian.Uint32(body), "", plainTargets})
		case 23, 43: // GetSelectionOwner, GetInputFocus
			p := packet(1, 32)
			if cp := f.copy.Load(); cp != nil {
				binary.LittleEndian.PutUint32(p[8:], cp.owner)
			}
			c.Write(p)
		case 24: // ConvertSelection
			requestor, prop = binary.LittleEndian.Uint32(body), binary.LittleEndian.Uint32(body[12:])
			target = binary.LittleEndian.Uint32(body[8:])
			p := packet(x11wire.EventSelectionNotify, 32)
			copy(p[8:], body[:16]) // requestor, selection, target, property
			f.asked.Store(f.name(binary.LittleEndian.Uint32(body[4:])), true)
			cp := f.copy.Load()
			if cp == nil {
				binary.LittleEndian.PutUint32(p[20:], x11wire.None)
				c.Write(p)
				continue
			}
			if f.name(target) == "TARGETS" {
				typ, format, value = x11wire.AtomATOM, 32, nil
				for _, name := range cp.targets {
					value = binary.LittleEndian.AppendUint32(value, f.atom(name))
				}
			} else {
				typ, format, value = target, 8, []byte(cp.text)
				if f.chunk != nil {
					typ, format, value = f.atom("INCR"), 32, make([]byte, 4)
				}
				f.reads.Add(1)
			}
			switch f.fault(f.name(target)) {
			case "drop":
				return
			case "hang":
				noAnswer()
				continue
			case "refuse":
				binary.LittleEndian.PutUint32(p[20:], x11wire.None)
			}
			c.Write(p)
		}
	}
}

func shortCheck(t *testing.T, d time.Duration) {
	old := sensitiveTimeout
	sensitiveTimeout = d
	t.Cleanup(func() { sensitiveTimeout = old })
}

// TestFakeX11WatchSensitive checks the answer of Watch when the check fails.
func TestFakeX11WatchSensitive(t *testing.T) {
	shortCheck(t, 50*time.Millisecond)
	plain, marked := plainTargets, markedTargets
	const lastName = "name of UTF8_STRING"

	for name, tt := range map[string]struct {
		targets []string
		request string // the request that fails
		action  string
		times   int32 // how often it fails
		want    bool
		checks  int32
	}{
		"plain":                    {targets: plain, want: false, checks: 1},
		"marked":                   {targets: marked, want: true, checks: 1},
		"plain, fails once":        {plain, "TARGETS", "hang", 1, false, 2},
		"marked, fails twice":      {marked, "TARGETS", "drop", 2, true, 3},
		"plain, always hangs":      {plain, "TARGETS", "hang", 100, true, 3},
		"plain, always drops":      {plain, "TARGETS", "drop", 100, true, 3},
		"refuses TARGETS":          {marked, "TARGETS", "refuse", 100, false, 1},
		"name drops once":          {marked, lastName, "drop", 1, true, 2},
		"name always drops":        {plain, lastName, "drop", 100, true, 3},
		"name always hangs":        {plain, lastName, "hang", 100, true, 3},
		"bad atom, plain":          {targets: []string{"bad", "UTF8_STRING"}, want: false, checks: 1},
		"bad atom before a marker": {targets: []string{"bad", x11SensitiveTarget}, want: true, checks: 1},
	} {
		t.Run(name, func(t *testing.T) {
			var fails, checks atomic.Int32
			f := &fakeX11{fault: func(request string) string {
				if request == "TARGETS" {
					checks.Add(1)
				}
				if request == tt.request && fails.Add(1) <= tt.times {
					return tt.action
				}
				return ""
			}}
			f.start(t)
			ch := startWatch(t, FmtText)
			f.copy.Store(&fakeCopy{2, "new", tt.targets})
			within(t, 3*time.Second, "delivery", func() {
				if d := <-ch; string(d.Bytes) != "new" || d.Format != FmtText || d.Sensitive != tt.want {
					t.Errorf("Watch delivered %q in format %d, sensitive %v, want new, %d, %v",
						d.Bytes, d.Format, d.Sensitive, FmtText, tt.want)
				}
			})
			if n := checks.Load(); n != tt.checks {
				t.Errorf("%d checks, want %d", n, tt.checks)
			}
		})
	}
}

func TestFakeX11WatchCancelDuringCheck(t *testing.T) {
	shortCheck(t, time.Hour) // only the cancel can end the check
	hanging := make(chan struct{}, 10)
	f := &fakeX11{fault: func(request string) string {
		if request != "TARGETS" {
			return ""
		}
		hanging <- struct{}{}
		return "hang"
	}}
	f.start(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := Watch(ctx, FmtText)
	f.copy.Store(&fakeCopy{2, "new", plainTargets})
	within(t, 3*time.Second, "check", func() { <-hanging })
	cancel()
	within(t, time.Second, "canceled Watch", func() {
		for d := range ch {
			if !d.Sensitive {
				t.Errorf("%q arrived as not sensitive without an answer", d.Bytes)
			}
		}
	})
	if n := len(hanging); n != 0 {
		t.Errorf("%d checks after the cancel", n)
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
	f.copy.Store(&fakeCopy{1, "", []string{"UTF8_STRING", "bad", "image/png"}})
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

// TestFakeX11WatchReplaced has a password disappear while Watch looks at it.
func TestFakeX11WatchReplaced(t *testing.T) {
	shortCheck(t, 50*time.Millisecond)
	next := &fakeCopy{3, "next", plainTargets}
	for name, tt := range map[string]struct {
		request string // the first request of this kind after the copy changes it
		action  string
		then    *fakeCopy
	}{
		"replaced before the check": {"UTF8_STRING", "", next},
		"replaced before a retry":   {"TARGETS", "hang", next},
		"gone before the check":     {"UTF8_STRING", "", nil},
		"gone before a retry":       {"TARGETS", "drop", nil},
	} {
		t.Run(name, func(t *testing.T) {
			var armed atomic.Bool
			f := &fakeX11{}
			f.fault = func(request string) string {
				if cp := f.copy.Load(); cp != nil && cp.text == "password" &&
					request == tt.request && armed.CompareAndSwap(true, false) {
					f.copy.Store(tt.then)
					return tt.action
				}
				return ""
			}
			f.start(t)
			ch := startWatch(t, FmtText)
			armed.Store(true)
			f.copy.Store(&fakeCopy{2, "password", markedTargets})
			expect(t, ch, "password", true)
			if tt.then != nil {
				expect(t, ch, "next", false)
			}
			// The same text without the marker gets its own answer.
			f.copy.Store(&fakeCopy{4, "password", plainTargets})
			expect(t, ch, "password", false)
		})
	}
}

// TestX11WatchOneShotOwner reads a password that can be pasted only once.
func TestX11WatchOneShotOwner(t *testing.T) {
	x11Ready(t)
	old := useWayland
	useWayland = false
	t.Cleanup(func() { useWayland = old })
	const mime = "application/x.clipx-one-shot"
	ch := startWatch(t, Register(mime))
	for range 3 {
		fakeOwner(t, func(x *x11conn, req x11wire.SelectionRequestEvent) {
			if target, _ := x.intern(mime); req.Target != target {
				return // another program
			}
			// Given up before the answer, so that nothing can be read after it.
			x.send(x11wire.SetSelectionOwner(x11wire.None, req.Selection, x11wire.CurrentTime))
			fakeAnswer(x, req, req.Target, 8, []byte("password"))
		}, func(*x11conn) {})
		within(t, 3*time.Second, "delivery", func() {
			if d := <-ch; string(d.Bytes) != "password" || !d.Sensitive {
				t.Errorf("Watch delivered %q, sensitive %v, want password, true", d.Bytes, d.Sensitive)
			}
		})
	}
}

func waitReads(t *testing.T, f *fakeX11, n int32) {
	t.Helper()
	n += f.reads.Load()
	waitFor(t, "polls", func() bool { return f.reads.Load() >= n })
}

// Neither the content at the start nor a delivered copy is reported again.
func TestFakeX11WatchReportsOnce(t *testing.T) {
	f := &fakeX11{}
	f.start(t)
	ch := startWatch(t, FmtText)
	waitReads(t, f, 2)
	f.copy.Store(&fakeCopy{2, "one", plainTargets})
	expect(t, ch, "one", false)
	waitReads(t, f, 3)
	f.copy.Store(&fakeCopy{2, "two", plainTargets})
	expect(t, ch, "two", false)
}

func TestFakeX11WatchPrimary(t *testing.T) {
	f := &fakeX11{}
	f.start(t)
	ch := startWatch(t, FmtText, FromPrimary())
	f.copy.Store(&fakeCopy{2, "selected", markedTargets})
	expect(t, ch, "selected", true)
	if _, ok := f.asked.Load("PRIMARY"); !ok {
		t.Error("PRIMARY was not read")
	}
	if _, ok := f.asked.Load("CLIPBOARD"); ok {
		t.Error("CLIPBOARD was read while watching PRIMARY")
	}
}

// TestFakeX11WatchFirstReadFails checks what is reported once a hanging owner is replaced or works again.
func TestFakeX11WatchFirstReadFails(t *testing.T) {
	for name, sameOwner := range map[string]bool{"same owner": true, "new owner": false} {
		t.Run(name, func(t *testing.T) {
			shortCeiling(t, 100*time.Millisecond)
			var hangs atomic.Bool
			hangs.Store(true)
			f := &fakeX11{fault: func(string) string {
				if hangs.Load() {
					return "hang"
				}
				return ""
			}}
			f.start(t)
			ch := startWatch(t, FmtText)
			if !sameOwner {
				f.copy.Store(&fakeCopy{2, "new", plainTargets})
			}
			hangs.Store(false)
			if sameOwner {
				waitReads(t, f, 2)
				f.copy.Store(&fakeCopy{2, "new", plainTargets})
			}
			expect(t, ch, "new", false)
		})
	}
}

// An app or server that hangs while Watch asks it must not block other calls.
func TestFakeX11WatchDoesNotBlockWrite(t *testing.T) {
	for name, tt := range map[string]struct {
		request string
		answers int32 // how many of these requests work before one hangs
	}{
		"first read":           {"UTF8_STRING", 0},
		"later read":           {"UTF8_STRING", 1},
		"check":                {"TARGETS", 0},
		"read after the check": {"UTF8_STRING", 2},
		// Each read asks for the owner too, and here the first one fails.
		"owner after a failed read": {"owner", 1},
		"owner after the next read": {"owner", 3},
	} {
		t.Run(name, func(t *testing.T) {
			shortLimits(t, time.Minute, time.Minute) // only the cancel can end the hang
			shortCheck(t, time.Minute)
			var requests, pastes atomic.Int32
			hanging := make(chan struct{}, 1)
			hangs := func(request string) bool {
				if request != tt.request || requests.Add(1) != tt.answers+1 {
					return false
				}
				hanging <- struct{}{}
				return true
			}
			f := &fakeX11{
				fault: func(request string) string {
					switch {
					case hangs(request):
						return "hang"
					case tt.request == "owner" && pastes.Add(1) == 1:
						return "drop"
					}
					return ""
				},
				mute: func(op byte) bool { return op == 23 && hangs("owner") }, // GetSelectionOwner
			}
			f.start(t)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				ch := Watch(ctx, FmtText)
				f.copy.Store(&fakeCopy{2, "new", plainTargets})
				for range ch {
				}
			}()
			t.Cleanup(func() {
				cancel()
				within(t, 3*time.Second, "canceled Watch", func() { <-done })
			})
			within(t, 3*time.Second, "hang", func() { <-hanging })
			var err error
			within(t, time.Second, "Write", func() { _, err = Write(context.Background(), FmtText, []byte("x")) })
			if err != nil {
				t.Errorf("Write = %v", err)
			}
		})
	}
}

func TestWatchIntervals(t *testing.T) {
	if watchInterval != 250*time.Millisecond || sensitiveTimeout != time.Second || wlReconnectInterval != time.Second {
		t.Errorf("intervals are %v, %v and %v, the docs say 250ms, 1s and 1s",
			watchInterval, sensitiveTimeout, wlReconnectInterval)
	}
}
