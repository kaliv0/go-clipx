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
	paste func()                          // if set, runs before the owner gets a request for text
	mute  func(opcode byte) bool          // leaves requests without an answer, 0 is the connection setup
	noise bool                            // sends unrelated events instead of a missing answer
	chunk func() []byte                   // if set, the next chunk of a large (INCR) paste of text, nil to stall
	write func(c net.Conn, packet []byte) // sends the content, c.Write if not set

	xfixes    bool // has the extension that reports a new owner
	copyMu    sync.Mutex
	listeners map[net.Conn]string // the selection each one subscribed to
	open      atomic.Int32        // connections

	conns atomic.Int32
	copy  atomic.Pointer[fakeCopy] // nil if nobody owns the clipboard
	reads atomic.Int32             // pastes of text
	asked sync.Map                 // names of the selections that were read
	mu    sync.Mutex
	atoms []string // the id is the index plus fakeAtomBase
}

const (
	fakeAtomBase    = 1000
	fakeXfixes      = 140 // opcode
	fakeXfixesEvent = 90
)

// setCopy changes the content and tells the listeners before anyone can ask for the new owner.
func (f *fakeX11) setCopy(cp *fakeCopy) {
	f.copyMu.Lock()
	defer f.copyMu.Unlock()
	f.announce(cp)
}

// announce is setCopy for a caller that holds copyMu.
func (f *fakeX11) announce(cp *fakeCopy) {
	f.copy.Store(cp)
	event := make([]byte, 32)
	event[0] = fakeXfixesEvent
	if cp != nil {
		binary.LittleEndian.PutUint32(event[8:], cp.owner)
	} else {
		event[1] = 1 // the owner window was destroyed
	}
	for c := range f.listeners {
		c.Write(event)
	}
}

// listening returns the selections that are listened to.
func (f *fakeX11) listening() (sels []string) {
	f.copyMu.Lock()
	defer f.copyMu.Unlock()
	for _, sel := range f.listeners {
		sels = append(sels, sel)
	}
	return sels
}

// dropListeners breaks the connections that only listen.
func (f *fakeX11) dropListeners() {
	f.copyMu.Lock()
	defer f.copyMu.Unlock()
	for c := range f.listeners {
		c.Close()
	}
	clear(f.listeners)
}

// inBothModes runs a test with owner events and with polling.
func inBothModes(t *testing.T, fn func(t *testing.T, xfixes bool)) {
	t.Run("events", func(t *testing.T) { fn(t, true) })
	t.Run("polling", func(t *testing.T) { fn(t, false) })
}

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
		f.setCopy(&fakeCopy{1, "old", plainTargets})
	}
	f.listeners = map[net.Conn]string{}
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
	f.open.Add(1)
	defer func() {
		c.Close()
		f.copyMu.Lock()
		delete(f.listeners, c)
		f.copyMu.Unlock()
		f.open.Add(-1)
	}()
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
		case 1: // CreateWindow
			if f.fault("CreateWindow") == "refuse" {
				p := packet(0, 32)
				p[1] = 14 // BadIDChoice
				c.Write(p)
			}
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
			f.setCopy(&fakeCopy{binary.LittleEndian.Uint32(body), "", plainTargets})
		case 98: // QueryExtension
			p := packet(1, 32)
			if f.xfixes && string(body[4:4+binary.LittleEndian.Uint16(body)]) == "XFIXES" {
				p[8], p[9], p[10] = 1, fakeXfixes, fakeXfixesEvent
			}
			c.Write(p)
		case fakeXfixes:
			request := map[byte]string{0: "QueryVersion", 2: "SelectSelectionInput"}[hdr[1]]
			if f.fault(request) == "refuse" {
				p := packet(0, 32)
				p[1] = 1 // BadRequest
				c.Write(p)
				continue
			}
			if request == "QueryVersion" {
				p := packet(1, 32)
				p[8] = 1
				c.Write(p)
				continue
			}
			if mask := binary.LittleEndian.Uint32(body[8:]); mask == 7 {
				f.copyMu.Lock()
				f.listeners[c] = f.name(binary.LittleEndian.Uint32(body[4:]))
				f.copyMu.Unlock()
			}
		case 23, 43: // GetSelectionOwner, GetInputFocus
			p := packet(1, 32)
			f.copyMu.Lock()
			cp := f.copy.Load()
			f.copyMu.Unlock()
			if cp != nil {
				binary.LittleEndian.PutUint32(p[8:], cp.owner)
			}
			c.Write(p)
		case 24: // ConvertSelection
			requestor, prop = binary.LittleEndian.Uint32(body), binary.LittleEndian.Uint32(body[12:])
			target = binary.LittleEndian.Uint32(body[8:])
			p := packet(x11wire.EventSelectionNotify, 32)
			copy(p[8:], body[:16]) // requestor, selection, target, property
			f.asked.Store(f.name(binary.LittleEndian.Uint32(body[4:])), true)
			if f.paste != nil && f.name(target) == "UTF8_STRING" {
				f.paste()
			}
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
func TestFakeX11WatchSensitive(t *testing.T) { inBothModes(t, testWatchSensitive) }

func testWatchSensitive(t *testing.T, xfixes bool) {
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
			f := &fakeX11{xfixes: xfixes, fault: func(request string) string {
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
			f.setCopy(&fakeCopy{2, "new", tt.targets})
			within(t, 3*time.Second, "delivery", func() {
				if d := <-ch; string(d.Bytes) != "new" || d.Format != FmtText || d.Sensitive != tt.want {
					t.Errorf("Watch delivered %q in format %d, sensitive %v, want new, %d, %v",
						d.Bytes, d.Format, d.Sensitive, FmtText, tt.want)
				}
			})
			if n := checks.Load(); n != tt.checks {
				t.Errorf("%d checks, want %d", n, tt.checks)
			}
			if n := f.reads.Load(); xfixes && n != 2 { // one at the start
				t.Errorf("%d reads, want 2", n)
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
	f.setCopy(&fakeCopy{2, "new", plainTargets})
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

// TestFakeX11WatchReplaced has a password disappear while Watch looks at it.
func TestFakeX11WatchReplaced(t *testing.T) { inBothModes(t, testWatchReplaced) }

func testWatchReplaced(t *testing.T, xfixes bool) {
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
			f := &fakeX11{xfixes: xfixes}
			f.fault = func(request string) string {
				if cp := f.copy.Load(); cp != nil && cp.text == "password" &&
					request == tt.request && armed.CompareAndSwap(true, false) {
					f.setCopy(tt.then)
					return tt.action
				}
				return ""
			}
			f.start(t)
			ch := startWatch(t, FmtText)
			armed.Store(true)
			f.setCopy(&fakeCopy{2, "password", markedTargets})
			unseen := xfixes && tt.request == "TARGETS" // replaced or gone before it was read
			if !xfixes || tt.then == nil && !unseen {
				expect(t, ch, "password", true)
			}
			if tt.then != nil {
				expect(t, ch, "next", false) // with events, the only one that is reported
			} else if unseen {
				settled(t, f, func() { f.setCopy(&fakeCopy{4, "other", plainTargets}) })
				expect(t, ch, "other", false)
			} else {
				// Another program may bring the password back without the mark.
				settled(t, f, func() { f.setCopy(&fakeCopy{4, "password", plainTargets}) })
			}
			f.setCopy(&fakeCopy{4, "later", plainTargets})
			expect(t, ch, "later", false)
		})
	}
}

// settled runs fn and waits until Watch has read the text after it.
func settled(t *testing.T, f *fakeX11, fn func()) {
	t.Helper()
	n := f.reads.Load() + 1
	fn()
	waitFor(t, "read", func() bool { return f.reads.Load() >= n })
	time.Sleep(20 * time.Millisecond) // for a wrong delivery
}

// TestX11WatchOneShotOwner reads a password that can be pasted only once.
func TestX11WatchOneShotOwner(t *testing.T) {
	x11Ready(t)
	old := useWayland
	useWayland = false
	t.Cleanup(func() { useWayland = old })
	const mime = "application/x.clipx-one-shot"
	ch := startWatch(t, Register(mime))
	for i := range 3 {
		password := fmt.Sprint("password ", i)
		fakeOwner(t, func(x *x11conn, req x11wire.SelectionRequestEvent) {
			if target, _ := x.intern(mime); req.Target != target {
				return // another program
			}
			// Given up before the answer, so that nothing can be read after it.
			x.send(x11wire.SetSelectionOwner(x11wire.None, req.Selection, x11wire.CurrentTime))
			fakeAnswer(x, req, req.Target, 8, []byte(password))
		}, func(*x11conn) {})
		within(t, 3*time.Second, "delivery", func() {
			if d := <-ch; string(d.Bytes) != password || !d.Sensitive {
				t.Errorf("Watch delivered %q, sensitive %v, want %q, true", d.Bytes, d.Sensitive, password)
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
	f.setCopy(&fakeCopy{2, "one", plainTargets})
	expect(t, ch, "one", false)
	waitReads(t, f, 3)
	f.setCopy(&fakeCopy{2, "two", plainTargets})
	expect(t, ch, "two", false)
}

func TestFakeX11WatchPrimary(t *testing.T) { inBothModes(t, testWatchPrimary) }

func testWatchPrimary(t *testing.T, xfixes bool) {
	f := &fakeX11{xfixes: xfixes}
	f.start(t)
	ch := startWatch(t, FmtText, FromPrimary())
	f.setCopy(&fakeCopy{2, "selected", markedTargets})
	expect(t, ch, "selected", true)
	if _, ok := f.asked.Load("PRIMARY"); !ok {
		t.Error("PRIMARY was not read")
	}
	if _, ok := f.asked.Load("CLIPBOARD"); ok {
		t.Error("CLIPBOARD was read while watching PRIMARY")
	}
	if sels := f.listening(); xfixes && !slices.Equal(sels, []string{"PRIMARY"}) {
		t.Errorf("listens to %v, want PRIMARY", sels)
	}
}

// TestFakeX11WatchFirstReadFails checks what is reported once a hanging owner is replaced or works again.
func TestFakeX11WatchFirstReadFails(t *testing.T) { inBothModes(t, testWatchFirstReadFails) }

func testWatchFirstReadFails(t *testing.T, xfixes bool) {
	reconnectEvery(t, 50*time.Millisecond)
	for name, sameOwner := range map[string]bool{"same owner": true, "new owner": false} {
		t.Run(name, func(t *testing.T) {
			shortCeiling(t, 100*time.Millisecond)
			var hangs atomic.Bool
			hangs.Store(true)
			f := &fakeX11{xfixes: xfixes, fault: func(string) string {
				if hangs.Load() {
					return "hang"
				}
				return ""
			}}
			f.start(t)
			ch := startWatch(t, FmtText)
			if !sameOwner {
				f.setCopy(&fakeCopy{2, "new", plainTargets})
			}
			if sameOwner {
				waitReads(t, f, 1)
				settled(t, f, func() { hangs.Store(false) })
				time.Sleep(20 * time.Millisecond)
				f.setCopy(&fakeCopy{2, "new", plainTargets})
			}
			hangs.Store(false)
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
				f.setCopy(&fakeCopy{2, "new", plainTargets})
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

// With events the clipboard is read only after a copy, and each one is reported once.
func TestFakeX11WatchEvents(t *testing.T) {
	f := &fakeX11{xfixes: true}
	f.start(t)
	ch := startWatch(t, FmtText)
	idle := func() {
		t.Helper()
		reads := f.reads.Load()
		time.Sleep(2*watchInterval + 50*time.Millisecond)
		if n := f.reads.Load() - reads; n != 0 {
			t.Errorf("%d reads while idle", n)
		}
	}
	idle()
	for i := range 20 {
		text := fmt.Sprint("copy ", i)
		cp := &fakeCopy{2, text, plainTargets}
		f.copyMu.Lock()
		f.announce(cp)
		f.announce(cp) // GNOME can take the clipboard twice for one copy
		f.copyMu.Unlock()
		expect(t, ch, text, false)
	}
	f.setCopy(nil)
	f.setCopy(&fakeCopy{3, "copy 19", plainTargets})
	f.setCopy(&fakeCopy{3, "last", markedTargets})
	expect(t, ch, "last", true)
	idle()
	if n := f.conns.Load(); f.open.Load() != 1 {
		t.Errorf("%d of %d connections open while idle, want 1", f.open.Load(), n)
	}
}

// When an app quits, GNOME takes over its content without the mark.
func TestFakeX11WatchHandover(t *testing.T) {
	inBothModes(t, func(t *testing.T, xfixes bool) {
		f := &fakeX11{xfixes: xfixes}
		f.copy.Store(&fakeCopy{1, "first password", markedTargets})
		f.start(t)
		ch := startWatch(t, FmtText)
		settled(t, f, func() { f.setCopy(&fakeCopy{9, "first password", plainTargets}) })
		f.setCopy(&fakeCopy{2, "password", markedTargets})
		expect(t, ch, "password", true)
		settled(t, f, func() { f.setCopy(&fakeCopy{9, "password", plainTargets}) })
		f.setCopy(&fakeCopy{3, "next", plainTargets})
		expect(t, ch, "next", false)
	})
	for _, during := range []string{"UTF8_STRING", "TARGETS", "name of TARGETS"} {
		t.Run("during "+during, func(t *testing.T) {
			f := &fakeX11{xfixes: true}
			f.fault = func(request string) string {
				if cp := f.copy.Load(); request == during && cp.owner == 2 {
					f.setCopy(&fakeCopy{9, "password", plainTargets})
				}
				return ""
			}
			f.start(t)
			ch := startWatch(t, FmtText)
			f.setCopy(&fakeCopy{2, "password", markedTargets})
			expect(t, ch, "password", true)
			f.setCopy(&fakeCopy{3, "next", plainTargets})
			expect(t, ch, "next", false)
		})
	}
}

// TestFakeX11WatchPasswordRace has a password arrive or lose its mark between the steps of Watch.
func TestFakeX11WatchPasswordRace(t *testing.T) {
	reconnectEvery(t, 50*time.Millisecond)
	plain := &fakeCopy{2, "text", plainTargets}
	marked := &fakeCopy{3, "password", markedTargets}
	takenOver := &fakeCopy{9, "password", plainTargets}
	for name, tt := range map[string]struct {
		first  *fakeCopy
		during string // the request for the first copy that is overtaken by then
		action string // and its answer
		lost   bool   // the listening connection, just before
		then   []*fakeCopy
		silent bool // the event already came with that for the first copy
	}{
		"arrives during the check":     {plain, "TARGETS", "", false, []*fakeCopy{marked}, false},
		"arrives after the check":      {plain, "paste", "", false, []*fakeCopy{marked}, false},
		"arrives and is taken over":    {plain, "paste", "", false, []*fakeCopy{marked, takenOver}, false},
		"arrives without a connection": {plain, "paste", "", true, []*fakeCopy{marked}, false},
		"taken over before the read":   {marked, "paste", "", false, []*fakeCopy{takenOver}, true},
		"taken over after a refusal":   {marked, "UTF8_STRING", "refuse", false, []*fakeCopy{takenOver}, false},
		"taken over after an error":    {marked, "UTF8_STRING", "drop", false, []*fakeCopy{takenOver}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeX11{xfixes: true}
			var armed atomic.Bool
			f.fault = func(request string) string {
				if request != tt.during || f.copy.Load() != tt.first || !armed.CompareAndSwap(true, false) {
					return ""
				}
				if tt.lost {
					f.dropListeners()
				}
				if tt.silent {
					f.copy.Store(tt.then[0])
					return ""
				}
				if tt.action != "" {
					// After the answer, so that the read has failed by then.
					time.AfterFunc(20*time.Millisecond, func() { f.setCopy(tt.then[0]) })
					return tt.action
				}
				f.copyMu.Lock()
				defer f.copyMu.Unlock()
				for _, cp := range tt.then {
					f.announce(cp)
				}
				return ""
			}
			f.paste = func() { f.fault("paste") }
			f.start(t)
			ch := startWatch(t, FmtText)
			armed.Store(true)
			f.setCopy(tt.first)
			expect(t, ch, "password", true)
			settled(t, f, func() { f.setCopy(&fakeCopy{4, "next", plainTargets}) })
			expect(t, ch, "next", false)
		})
	}
}

// The check after the read can see the mark of a newer copy, which another program then takes over.
func TestFakeX11WatchMarkOfNewerCopy(t *testing.T) {
	shortCheck(t, 50*time.Millisecond)
	for name, replaced := range map[string]int32{"first try": 0, "last try": 3} {
		t.Run(name, func(t *testing.T) {
			f := &fakeX11{xfixes: true}
			var pastes, hangs, afterRead atomic.Int32
			f.fault = func(request string) string {
				if request == "TARGETS" && pastes.Load() == replaced && hangs.Add(1) == 1 {
					return "hang"
				}
				if request == "UTF8_STRING" && f.copy.Load().owner == 2 && pastes.Add(1) <= replaced {
					f.setCopy(&fakeCopy{2, fmt.Sprint("text ", pastes.Load()), plainTargets})
				}
				return ""
			}
			f.mute = func(op byte) bool {
				if op == 23 && pastes.Load() == replaced+1 { // GetSelectionOwner
					switch afterRead.Add(1) {
					case 1: // of the second check
						f.setCopy(&fakeCopy{3, "password", markedTargets})
					case 2: // of the look for newer events
						f.setCopy(&fakeCopy{9, "password", plainTargets})
					}
				}
				return false
			}
			f.start(t)
			ch := startWatch(t, FmtText)
			f.setCopy(&fakeCopy{2, "text 0", plainTargets})
			if replaced == 3 {
				expect(t, ch, "text 3", true)
			}
			expect(t, ch, "password", true)
		})
	}
}

// An app that copies all the time must not silence Watch.
func TestFakeX11WatchConstantCopying(t *testing.T) {
	f := &fakeX11{xfixes: true}
	var copies atomic.Int32
	f.fault = func(request string) string {
		if n := copies.Load(); request == "UTF8_STRING" && n > 0 && n < 7 {
			copies.Add(1)
			f.setCopy(&fakeCopy{2, fmt.Sprint("copy ", n+1), plainTargets})
		}
		return ""
	}
	f.start(t)
	ch := startWatch(t, FmtText)
	copies.Store(1)
	f.setCopy(&fakeCopy{2, "copy 1", plainTargets})
	expect(t, ch, "copy 4", true)
	expect(t, ch, "copy 7", false)
	if n := f.reads.Load(); n != 8 { // one at the start
		t.Errorf("%d reads, want 8", n)
	}
}

// TestFakeX11WatchRetries has the first reads of a copy fail.
func TestFakeX11WatchRetries(t *testing.T) {
	reconnectEvery(t, 50*time.Millisecond)
	for name, tt := range map[string]struct {
		action   string
		from, to int32 // which of the reads of the copy fail
		reads    int32
	}{
		"error":                  {"drop", 1, 4, 5},
		"refused once":           {"refuse", 1, 1, 2},
		"refused twice":          {"refuse", 1, 2, 3},
		"always refused":         {"refuse", 1, 100, 3},
		"only one paste allowed": {"refuse", 2, 100, 1},
	} {
		t.Run(name, func(t *testing.T) {
			var reads atomic.Int32
			f := &fakeX11{xfixes: true}
			f.fault = func(request string) string {
				if request != "UTF8_STRING" || f.copy.Load().text != "new" {
					return ""
				}
				if n := reads.Add(1); n >= tt.from && n <= tt.to {
					return tt.action
				}
				return ""
			}
			f.start(t)
			ch := startWatch(t, FmtText)
			f.setCopy(&fakeCopy{2, "new", plainTargets})
			if tt.from > 1 || tt.to < 100 {
				expect(t, ch, "new", false)
			} else {
				waitFor(t, "last retry", func() bool { return reads.Load() == tt.reads })
			}
			time.Sleep(watchInterval + 50*time.Millisecond)
			if n := reads.Load(); n != tt.reads {
				t.Errorf("%d reads, want %d", n, tt.reads)
			}
			f.setCopy(&fakeCopy{2, "next", plainTargets})
			expect(t, ch, "next", false)
		})
	}
}

// A password without the watched format must not mark a later copy.
func TestFakeX11WatchMarkEnds(t *testing.T) {
	f := &fakeX11{xfixes: true}
	var refusals atomic.Int32
	f.fault = func(request string) string {
		if request == "UTF8_STRING" && f.copy.Load().owner == 2 {
			refusals.Add(1)
			return "refuse"
		}
		return ""
	}
	f.start(t)
	ch := startWatch(t, FmtText)
	f.setCopy(&fakeCopy{2, "", []string{"TARGETS", "image/png", x11SensitiveTarget}})
	waitFor(t, "last retry", func() bool { return refusals.Load() == 3 })
	time.Sleep(50 * time.Millisecond) // for the answer
	f.setCopy(&fakeCopy{3, "next", plainTargets})
	expect(t, ch, "next", false)
}

// A copy that arrives during the last retry for another one gets retries of its own.
func TestFakeX11WatchRetriesNewCopy(t *testing.T) {
	f := &fakeX11{xfixes: true}
	var checks, refusals atomic.Int32
	f.fault = func(request string) string {
		switch cp := f.copy.Load(); {
		case cp.owner == 2 && request == "TARGETS" && checks.Add(1) == 3:
			f.setCopy(&fakeCopy{3, "new", plainTargets})
		case cp.owner == 2 && request == "UTF8_STRING", cp.owner == 3 && request == "UTF8_STRING" && refusals.Add(1) == 1:
			return "refuse"
		}
		return ""
	}
	f.start(t)
	ch := startWatch(t, FmtText)
	f.setCopy(&fakeCopy{2, "refused", plainTargets})
	expect(t, ch, "new", false)
}

// A copy made while no connection listens is reported once there is one again.
func TestFakeX11WatchLostConnection(t *testing.T) {
	reconnectEvery(t, 50*time.Millisecond)
	f := &fakeX11{xfixes: true}
	f.start(t)
	ch := startWatch(t, FmtText)
	for i := range 3 {
		f.dropListeners()
		text := fmt.Sprint("copy ", i)
		f.setCopy(&fakeCopy{2, text, plainTargets})
		expect(t, ch, text, false)
		settled(t, f, f.dropListeners) // the same content is not reported again
	}
	f.setCopy(&fakeCopy{2, "last", plainTargets})
	expect(t, ch, "last", false)
}

// TestFakeX11WatchWithoutEvents has a server that cannot report changes, now or ever.
func TestFakeX11WatchWithoutEvents(t *testing.T) {
	reconnectEvery(t, 50*time.Millisecond)
	for name, tt := range map[string]struct {
		refused string
		silent  int32 // how many requests for the extension get no answer
		listens int
	}{
		"version refused":      {"QueryVersion", 0, 0},
		"subscription refused": {"SelectSelectionInput", 0, 0},
		"silent at first":      {"", 1, 1},
		"always silent":        {"", 1000, 0},
	} {
		t.Run(name, func(t *testing.T) {
			shortLimits(t, 200*time.Millisecond, time.Minute)
			var asked atomic.Int32
			f := &fakeX11{xfixes: true, fault: func(request string) string {
				if request == tt.refused {
					return "refuse"
				}
				return ""
			}, mute: func(op byte) bool { return op == 98 && asked.Add(1) <= tt.silent }}
			f.start(t)
			ch := startWatch(t, FmtText)
			for i := range 3 {
				text := fmt.Sprint("copy ", i)
				f.setCopy(&fakeCopy{2, text, plainTargets})
				expect(t, ch, text, false)
			}
			if tt.silent < 1000 {
				waitFor(t, "listeners", func() bool { return len(f.listening()) == tt.listens })
			}
			if n := asked.Load(); tt.silent == 0 && n != 1 {
				t.Errorf("asked %d times for the extension, want once", n)
			}
		})
	}
}

// TestFakeX11WatchCancel checks that a cancel ends Watch at once and leaves no connection.
func TestFakeX11WatchCancel(t *testing.T) {
	const listen, owner = 98, 23 // opcodes
	for name, tt := range map[string]struct {
		request string // hangs once there is a copy
		action  string
		opcode  byte // gets no answer
		skip    int32
		lost    bool // the listening connection
	}{
		"idle":                       {},
		"during a read":              {request: "UTF8_STRING", action: "hang"},
		"during a check":             {request: "TARGETS", action: "hang"},
		"before another read":        {request: "UTF8_STRING", action: "drop"},
		"before another connection":  {lost: true},
		"while connecting":           {lost: true, opcode: listen, skip: 1},
		"while asking for events":    {opcode: owner, skip: 1},
		"while asking for newer one": {opcode: owner, skip: 4},
		"undelivered":                {request: "full"},
	} {
		t.Run(name, func(t *testing.T) {
			shortLimits(t, time.Minute, time.Minute)
			shortCheck(t, time.Minute)
			if tt.opcode == listen {
				reconnectEvery(t, time.Millisecond)
			} else {
				reconnectEvery(t, time.Minute)
			}
			var requests atomic.Int32
			hanging := make(chan struct{}, 100)
			f := &fakeX11{xfixes: true}
			f.fault = func(request string) string {
				if request == tt.request && f.copy.Load().owner == 2 {
					hanging <- struct{}{}
					return tt.action
				}
				return ""
			}
			f.mute = func(op byte) bool {
				if op == 0 || op != tt.opcode || requests.Add(1) <= tt.skip {
					return false
				}
				hanging <- struct{}{}
				return true
			}
			f.start(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch := Watch(ctx, FmtText)
			if tt.lost {
				f.dropListeners()
			}
			if tt.request != "" || tt.opcode == owner {
				f.setCopy(&fakeCopy{2, "new", plainTargets})
			}
			if tt.request == "full" {
				for i := range 3 { // nobody receives
					settled(t, f, func() { f.setCopy(&fakeCopy{2, fmt.Sprint(i), plainTargets}) })
				}
			} else if tt.request != "" || tt.opcode != 0 {
				within(t, 3*time.Second, "hang", func() { <-hanging })
			}
			time.Sleep(20 * time.Millisecond)
			cancel()
			within(t, 500*time.Millisecond, "canceled Watch", func() {
				for range ch {
				}
			})
			waitFor(t, "end of the connections", func() bool { return f.open.Load() == 0 })
		})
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

// TestX11EventsLongConnection uses more requests than a sequence number can count.
func TestX11EventsLongConnection(t *testing.T) {
	f := &fakeX11{xfixes: true}
	f.start(t)
	ctx := &hookCtx{Context: context.Background()}
	e := &x11Events{ctx: ctx}
	e.listen()
	if e.x == nil {
		t.Fatal("no connection for events")
	}
	n := 1<<16 - 3 - int(e.x.seq)
	if _, err := e.x.c.Write(bytes.Repeat([]byte{127, 0, 1, 0}, n)); err != nil { // NoOperation
		t.Fatal(err)
	}
	e.x.seq += uint16(n)
	for i := range 6 {
		f.setCopy(&fakeCopy{2, "new", plainTargets})
		if e.sync(); !e.changed || e.x == nil {
			t.Fatalf("round trip %d missed the event, connected %v", i, e.x != nil)
		}
		e.changed = false
		if e.sync(); e.changed {
			t.Fatalf("round trip %d found an event again", i)
		}
	}
	if n := ctx.waiting.Load(); n != 1 {
		t.Errorf("%d hooks while idle, want 1", n)
	}
	e.close()
	if n := ctx.waiting.Load(); n != 0 {
		t.Errorf("%d hooks left", n)
	}
}
