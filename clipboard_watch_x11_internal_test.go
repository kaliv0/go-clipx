//go:build linux && !android

package clipx

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	x11wire "golang.design/x/x11"
)

// inBothModes runs a test with owner events and with polling.
func inBothModes(t *testing.T, fn func(t *testing.T, xfixes bool)) {
	t.Run("events", func(t *testing.T) { fn(t, true) })
	t.Run("polling", func(t *testing.T) { fn(t, false) })
}

func shortCheck(t *testing.T, d time.Duration) { setFor(t, &sensitiveTimeout, d) }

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
			want := int32(3) // at the start, the copy, and again after the check
			if tt.want {
				want = 2
			}
			if n := f.reads.Load(); xfixes && n != want {
				t.Errorf("%d reads, want %d", n, want)
			}
		})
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
			expect(t, ch, "password", true)
			if tt.then != nil {
				expect(t, ch, "next", false)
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
	setFor(t, &useWayland, false)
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
			if sameOwner {
				waitReads(t, f, 1)
				settled(t, f, func() { hangs.Store(false) })
				time.Sleep(20 * time.Millisecond)
			}
			f.setCopy(&fakeCopy{2, "new", plainTargets})
			hangs.Store(false)
			expect(t, ch, "new", false)
		})
	}
}

// After a failed first read, a copy from the same window is still new.
func TestFakeX11WatchFirstReadFailsThenCopy(t *testing.T) {
	reconnectEvery(t, time.Minute) // only the event can cause the next read
	shortCeiling(t, 100*time.Millisecond)
	var hangs atomic.Bool
	hangs.Store(true)
	f := &fakeX11{xfixes: true, fault: func(request string) string {
		if request == "UTF8_STRING" && hangs.Load() {
			return "hang"
		}
		return ""
	}}
	f.start(t)
	ch := startWatch(t, FmtText)
	hangs.Store(false)
	f.setCopy(&fakeCopy{1, "new", plainTargets})
	expect(t, ch, "new", false)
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
	time.Sleep(200 * time.Millisecond) // for one read per event that is left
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
	for _, during := range []string{"TARGETS", "name of TARGETS"} {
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

// TestFakeX11WatchRetries has the first reads of a copy fail.
func TestFakeX11WatchRetries(t *testing.T) {
	reconnectEvery(t, 50*time.Millisecond)
	for name, tt := range map[string]struct {
		action   string
		from, to int32 // which of the reads of the copy fail
		reads    int32
	}{
		"error":          {"drop", 1, 4, 6}, // the last one is after the check
		"refused once":   {"refuse", 1, 1, 3},
		"always refused": {"refuse", 1, 100, 2},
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
			if tt.to < 100 {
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

// heldCtx holds whoever asks for its error after the cancel, until release is closed.
type heldCtx struct {
	context.Context
	release chan struct{}
}

func (c heldCtx) Err() error {
	err := c.Context.Err()
	if err != nil {
		<-c.release
	}
	return err
}

// A cancel during a delivery must not close the channel before Watch has stopped.
func TestFakeX11WatchCancelDelivery(t *testing.T) {
	hanging := make(chan struct{}, 1)
	f := &fakeX11{xfixes: true}
	f.fault = func(request string) string {
		if request == "TARGETS" && f.copy.Load().text == "second" {
			hanging <- struct{}{}
			return "hang"
		}
		return ""
	}
	f.start(t)
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := heldCtx{parent, make(chan struct{})}
	ch := Watch(ctx, FmtText)
	settled(t, f, func() { f.setCopy(&fakeCopy{2, "first", plainTargets}) }) // nobody receives it
	f.setCopy(&fakeCopy{2, "second", plainTargets})
	within(t, 3*time.Second, "hang", func() { <-hanging }) // the watcher is busy
	cancel()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for range ch {
		}
	}()
	select {
	case <-ended:
		t.Error("the channel closed while the watcher was still running")
	case <-time.After(50 * time.Millisecond):
	}
	close(ctx.release)
	within(t, 3*time.Second, "canceled Watch", func() { <-ended })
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
		"while asking for the owner": {opcode: owner, skip: 1},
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
				for d := range ch {
					if !d.Sensitive && tt.request != "full" {
						t.Errorf("%q arrived as not sensitive without an answer", d.Bytes)
					}
				}
			})
			if n := len(hanging); n != 0 {
				t.Errorf("%d more requests after the cancel", n)
			}
			waitFor(t, "end of the connections", func() bool { return f.open.Load() == 0 })
		})
	}
}
