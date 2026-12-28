//go:build linux && !android

package clipx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	x11wire "golang.design/x/x11"
)

const incrTarget = "application/x.clipx-incr"

// incrData returns n bytes in which a lost, repeated or swapped chunk shows.
func incrData(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i ^ i>>8 ^ i>>16)
	}
	return b
}

func incrWrite(t *testing.T, sel selection, data []byte, loops int) <-chan struct{} {
	t.Helper()
	changed, err := x11WriteAll(context.Background(), sel, []x11Payload{{incrTarget, data}}, loops)
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

func incrRead(t *testing.T, sel selection, want []byte) {
	t.Helper()
	got, err := x11Read(context.Background(), sel, incrTarget)
	incrCompare(t, got, err, want)
}

func incrCompare(t *testing.T, got []byte, err error, want []byte) {
	t.Helper()
	if err != nil {
		t.Errorf("read of %d bytes: %v", len(want), err)
	} else if !bytes.Equal(got, want) {
		t.Errorf("read %d bytes that differ from the %d written", len(got), len(want))
	}
}

func incrConn(t *testing.T) *x11conn {
	t.Helper()
	x, err := x11Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { x.Close() })
	x.c.SetReadDeadline(time.Now().Add(20 * time.Second))
	return x
}

// incrStart requests the clipboard and stops where the owner waits for the
// INCR property to be deleted.
func incrStart(t *testing.T, x *x11conn) (prop uint32) {
	t.Helper()
	prop, err := x.convert("CLIPBOARD", incrTarget)
	if err != nil || prop == x11wire.None {
		t.Fatalf("convert = %d, %v", prop, err)
	}
	return prop
}

func incrFinish(t *testing.T, x *x11conn, prop uint32, want []byte) {
	t.Helper()
	incr, _ := x.intern("INCR")
	typ, size, err := x.takeProperty(prop)
	if err != nil || typ != incr {
		t.Fatalf("property type = %d, %v, want INCR", typ, err)
	}
	if len(size) != 4 || binary.LittleEndian.Uint32(size) != uint32(len(want)) {
		t.Errorf("announced size = %v, want %d", size, len(want))
	}
	got, err := x.readIncr(prop, size)
	incrCompare(t, got, err, want)
}

func setStallTimeout(t *testing.T, d time.Duration) {
	old := x11StallTimeout
	x11StallTimeout = d
	t.Cleanup(func() { x11StallTimeout = old })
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

func selectionOwner(t *testing.T, x *x11conn) uint32 {
	t.Helper()
	sel, _ := x.intern("CLIPBOARD")
	seq, _ := x.send(x11wire.GetSelectionOwner(sel))
	p, err := x.reply(seq)
	if err != nil {
		t.Fatal(err)
	}
	return p.SelectionOwner()
}

// waitWindowGone waits until the connection that owns the window is closed.
func waitWindowGone(t *testing.T, x *x11conn, window uint32) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		seq, _ := x.send(x11wire.GetProperty(false, window, x11wire.AtomATOM, 0, 0, 0))
		if _, err := x.reply(seq); err != nil {
			return
		}
	}
	t.Fatal("the connection of the write is still open")
}

func TestX11LargeRoundTrip(t *testing.T) {
	x11Ready(t)
	limit := incrConn(t).maxData
	for _, sel := range []selection{selClipboard, selPrimary} {
		for _, n := range []int{limit, limit + 1, 2 * limit, 300_000, 1<<20 + 1, 5_000_000} {
			want := incrData(n)
			incrWrite(t, sel, want, 0)
			incrRead(t, sel, want)
		}
	}
}

func TestX11LargeXclip(t *testing.T) {
	x11Ready(t)
	if _, err := exec.LookPath("xclip"); err != nil {
		t.Skip("xclip not found")
	}
	for name, sel := range map[string]selection{"clipboard": selClipboard, "primary": selPrimary} {
		for _, n := range []int{300_000, 1<<20 + 1, 5_000_000} {
			want := incrData(n)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			incrWrite(t, sel, want, 0)
			got, err := exec.CommandContext(ctx, "xclip", "-selection", name, "-t", incrTarget, "-o").Output()
			incrCompare(t, got, err, want)

			// Other bytes, so that a failed copy does not read back our own write.
			want[0]++
			in := exec.CommandContext(ctx, "xclip", "-selection", name, "-t", incrTarget, "-i")
			in.Stdin = bytes.NewReader(want)
			if err := in.Run(); err != nil {
				t.Fatal(err)
			}
			incrRead(t, sel, want)
		}
	}
}

// TestX11ConcurrentTransfers pastes a large and a small value many times at
// once, next to a requestor that stalls and one whose window disappears.
func TestX11ConcurrentTransfers(t *testing.T) {
	x11Ready(t)
	large, small := incrData(2_000_000), []byte("small")
	if _, err := x11WriteAll(context.Background(), selClipboard, []x11Payload{{incrTarget, large}, {"UTF8_STRING", small}}, 0); err != nil {
		t.Fatal(err)
	}
	stalled, gone := incrConn(t), incrConn(t)
	prop := incrStart(t, stalled)
	if _, _, err := gone.takeProperty(incrStart(t, gone)); err != nil {
		t.Fatal(err)
	}
	gone.Close()

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { incrRead(t, selClipboard, large) })
		wg.Go(func() {
			got, err := x11Read(context.Background(), selClipboard, "UTF8_STRING")
			incrCompare(t, got, err, small)
		})
		wg.Go(func() {
			names, err := x11Targets(context.Background(), selClipboard)
			if err != nil || len(names) != 3 {
				t.Errorf("targets = %v, %v, want 3", names, err)
			}
		})
	}
	wg.Wait()
	incrFinish(t, stalled, prop, large) // late, but within the limit
}

// TestX11TransfersToOneWindow runs two transfers to different properties of
// the same window in turns, and checks that ending one does not stop the other.
func TestX11TransfersToOneWindow(t *testing.T) {
	x11Ready(t)
	a, b := incrData(1_000_000), incrData(600_000)
	const second = incrTarget + "-2"
	if _, err := x11WriteAll(context.Background(), selClipboard, []x11Payload{{incrTarget, a}, {second, b}}, 0); err != nil {
		t.Fatal(err)
	}
	x := incrConn(t)
	sel, _ := x.intern("CLIPBOARD")
	x.send(x11SelectEvents(x.win, x11PropertyChangeMask))
	got, ended := map[uint32][]byte{}, map[uint32]bool{}
	var props []uint32
	for _, target := range []string{incrTarget, second} {
		atom, _ := x.intern(target)
		props = append(props, atom)
		x.send(x11wire.ConvertSelection(x.win, sel, atom, atom, x11wire.CurrentTime))
	}
	incr, _ := x.intern("INCR")
	for len(ended) < 2 {
		p, err := x.nextEvent()
		if err != nil {
			t.Fatal(err)
		}
		if p.EventCode() != x11EventPropertyNotify {
			continue
		}
		prop, deleted := x11PropertyNotify(p)
		if deleted {
			continue
		}
		typ, chunk, err := x.takeProperty(prop.atom)
		if err != nil {
			t.Fatal(err)
		}
		if typ == incr || typ == x11wire.None {
			continue
		}
		got[prop.atom] = append(got[prop.atom], chunk...)
		if len(chunk) == 0 {
			ended[prop.atom] = true
		}
	}
	incrCompare(t, got[props[0]], nil, a)
	incrCompare(t, got[props[1]], nil, b)
}

func TestX11LoopsCountsLargeTransferOnce(t *testing.T) {
	x11Ready(t)
	want := incrData(2_000_000)
	changed := incrWrite(t, selClipboard, want, 2)
	incrRead(t, selClipboard, want)

	x := incrConn(t)
	prop := incrStart(t, x) // the last serve, still running
	if got, err := x11Read(context.Background(), selClipboard, incrTarget); got != nil || err != nil {
		t.Fatalf("read after the last serve = %d bytes, %v, want nothing", len(got), err)
	}
	select {
	case <-changed:
		t.Fatal("the channel fired before the last transfer was done")
	default:
	}
	incrFinish(t, x, prop, want)
	fired(t, changed, 5*time.Second)
}

func TestX11OwnershipLostDuringTransfer(t *testing.T) {
	x11Ready(t)
	old, replacement := incrData(2_000_000), []byte("newer")
	changed := incrWrite(t, selClipboard, old, 0)
	x := incrConn(t)
	owner := selectionOwner(t, x)
	prop := incrStart(t, x)

	newer := incrWrite(t, selClipboard, replacement, 0)
	fired(t, changed, time.Second)
	incrRead(t, selClipboard, replacement)
	select {
	case <-changed:
		t.Fatal("the channel was closed before the running paste was finished")
	case <-time.After(50 * time.Millisecond):
	}
	incrFinish(t, x, prop, old)
	closed(t, changed, time.Second)
	waitWindowGone(t, x, owner)

	select {
	case <-newer:
		t.Fatal("the end of the old write dropped the newer one")
	default:
	}
}

// TestX11StalledTransferIsDropped checks that the connection of a write ends
// although a requestor stalls or disappears.
func TestX11StalledTransferIsDropped(t *testing.T) {
	x11Ready(t)
	setStallTimeout(t, 300*time.Millisecond)
	for _, disappears := range []bool{false, true} {
		for _, loops := range []int{0, 1} {
			changed := incrWrite(t, selClipboard, incrData(1_000_000), loops)
			observer, requestor := incrConn(t), incrConn(t)
			owner := selectionOwner(t, observer)
			prop := incrStart(t, requestor)
			if _, _, err := requestor.takeProperty(prop); err != nil {
				t.Fatal(err)
			}
			if disappears {
				requestor.Close()
			}
			if loops == 0 {
				incrWrite(t, selClipboard, []byte("newer"), 0)
				fired(t, changed, 200*time.Millisecond) // before the stall limit
			} else {
				fired(t, changed, 3*time.Second)
			}
			closed(t, changed, 3*time.Second)
			waitWindowGone(t, observer, owner)
		}
	}
}

// fakeOwner takes the clipboard and leaves the answers to the callbacks, which
// run in one goroutine per owner.
func fakeOwner(t *testing.T, onRequest func(*x11conn, x11wire.SelectionRequestEvent), onDelete func(*x11conn)) {
	t.Helper()
	x := incrConn(t)
	sel, _ := x.intern("CLIPBOARD")
	x.intern("INCR")
	x.intern("TARGETS")
	x.send(x11wire.SetSelectionOwner(x.win, sel, x11wire.CurrentTime))
	if selectionOwner(t, x) != x.win {
		t.Fatal("not the owner")
	}
	go func() {
		for {
			p, err := x.nextEvent()
			if err != nil {
				return
			}
			switch p.EventCode() {
			case x11wire.EventSelectionRequest:
				onRequest(x, p.SelectionRequest())
			case x11EventPropertyNotify:
				if _, deleted := x11PropertyNotify(p); deleted {
					onDelete(x)
				}
			}
		}
	}()
}

func fakeAnswer(x *x11conn, req x11wire.SelectionRequestEvent, typ uint32, format byte, data []byte) {
	x.send(x11wire.ChangeProperty(req.Requestor, req.Property, typ, format, data))
	x.send(x11wire.SendSelectionNotify(x11wire.SelectionNotify{
		Requestor: req.Requestor, Selection: req.Selection, Target: req.Target, Property: req.Property}))
}

// TestX11ReadIncompleteTransfer reads from an owner that breaks off a transfer.
func TestX11ReadIncompleteTransfer(t *testing.T) {
	x11Ready(t)
	for name, tt := range map[string]struct {
		size  uint32
		again bool // announces a second transfer after the first chunk
		ends  bool
	}{
		"stops":           {size: 1000},
		"ends early":      {size: 1000, ends: true},
		"announces again": {size: 4, again: true, ends: true},
	} {
		t.Run(name, func(t *testing.T) {
			var req x11wire.SelectionRequestEvent
			step := 0
			fakeOwner(t, func(x *x11conn, r x11wire.SelectionRequestEvent) {
				req = r
				x.send(x11SelectEvents(req.Requestor, x11PropertyChangeMask))
				fakeAnswer(x, req, x.atoms["INCR"], 32, binary.LittleEndian.AppendUint32(nil, tt.size))
			}, func(x *x11conn) {
				step++
				switch {
				case step == 1:
					x.send(x11wire.ChangeProperty(req.Requestor, req.Property, req.Target, 8, []byte("part")))
				case step == 2 && tt.again:
					x.send(x11wire.ChangeProperty(req.Requestor, req.Property, x.atoms["INCR"], 32, []byte("size")))
				case tt.ends:
					x.send(x11wire.ChangeProperty(req.Requestor, req.Property, req.Target, 8, nil))
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			if got, err := x11Read(ctx, selClipboard, incrTarget); err == nil || got != nil {
				t.Fatalf("read = %q, %v, want an error and no data", got, err)
			}
		})
	}
}

// TestX11ReadIgnoresOtherAnswers has the owner answer another target of the
// same window first, as after a read that timed out.
func TestX11ReadIgnoresOtherAnswers(t *testing.T) {
	x11Ready(t)
	fakeOwner(t, func(x *x11conn, req x11wire.SelectionRequestEvent) {
		hint, _ := x.intern(x11SensitiveTarget)
		text, _ := x.intern("UTF8_STRING")
		targets := x.atoms["TARGETS"]
		answer := func(target uint32) {
			r := req
			r.Target = target
			if target == targets {
				fakeAnswer(x, r, x11wire.AtomATOM, 32, x11wire.AtomList(targets, text, hint))
			} else {
				fakeAnswer(x, r, text, 8, []byte("text"))
			}
		}
		other := targets
		if req.Target == targets {
			other = text
		}
		answer(other)
		time.Sleep(50 * time.Millisecond) // so that the reader sees the wrong answer alone
		answer(req.Target)
	}, func(*x11conn) {})

	got, err := x11Read(context.Background(), selClipboard, "UTF8_STRING")
	incrCompare(t, got, err, []byte("text"))
	if marked, err := x11Sensitive(context.Background(), selClipboard); err != nil || !marked {
		t.Errorf("sensitive = %v, %v, want true", marked, err)
	}
}

// TestX11LateAnswerToEarlierRead has an owner answer a read that timed out
// while a later one waits for a newer owner.
func TestX11LateAnswerToEarlierRead(t *testing.T) {
	x11Ready(t)
	observer, spare := incrConn(t), incrConn(t)
	asked := make(chan struct{})
	var old *x11conn
	var oldReq x11wire.SelectionRequestEvent
	fakeOwner(t, func(x *x11conn, req x11wire.SelectionRequestEvent) {
		old, oldReq = x, req
		close(asked)
	}, func(*x11conn) {})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := x11Read(ctx, selClipboard, incrTarget); err == nil {
		t.Fatal("the read did not time out")
	}
	<-asked
	// The newer owner gets the ids of spare, which leaves those of the first
	// read to the second one.
	spare.Close()
	waitWindowGone(t, observer, spare.win)
	fakeOwner(t, func(x *x11conn, req x11wire.SelectionRequestEvent) {
		fakeAnswer(old, oldReq, oldReq.Target, 8, []byte("old"))
		time.Sleep(50 * time.Millisecond) // so that the late answer arrives alone
		fakeAnswer(x, req, req.Target, 8, []byte("new"))
	}, func(*x11conn) {})
	incrRead(t, selClipboard, []byte("new"))
}

// incrAbandon starts a transfer and leaves it when its first chunk is there.
func incrAbandon(t *testing.T, x *x11conn) (prop uint32) {
	t.Helper()
	prop = incrStart(t, x)
	if _, _, err := x.takeProperty(prop); err != nil {
		t.Fatal(err)
	}
	for {
		p, err := x.nextEvent()
		if err != nil {
			t.Fatal(err)
		}
		if p.EventCode() == x11EventPropertyNotify {
			if _, deleted := x11PropertyNotify(p); !deleted {
				return prop
			}
		}
	}
}

func TestX11AbandonedTransferSameOwner(t *testing.T) {
	x11Ready(t)
	large, small := incrData(1_000_000), []byte("small")
	if _, err := x11WriteAll(context.Background(), selClipboard, []x11Payload{{incrTarget, large}, {"UTF8_STRING", small}}, 0); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"UTF8_STRING", "TARGETS"} {
		x := incrConn(t)
		incrAbandon(t, x)
		got, err := x.readTarget("CLIPBOARD", target)
		if err != nil || len(got) == 0 || len(got) > 100 {
			t.Fatalf("%s = %d bytes, %v", target, len(got), err)
		}
		// The owner has seen the deletion once it has answered a later request.
		read, err := x11Read(context.Background(), selClipboard, "UTF8_STRING")
		incrCompare(t, read, err, small)
		if typ, stray, err := x.takeProperty(x.atoms["GOLANG_DESIGN_DATA"]); err != nil || typ != x11wire.None {
			t.Fatalf("%d stray bytes after %s, %v", len(stray), target, err)
		}
		// The property still works for a large paste.
		incrFinish(t, x, incrStart(t, x), large)
	}
}

func TestX11AbandonedTransferNewOwner(t *testing.T) {
	x11Ready(t)
	old, newer := incrData(1_000_000), bytes.Repeat([]byte("new"), 300_000)
	for range 10 {
		incrWrite(t, selClipboard, old, 0)
		x := incrConn(t)
		incrAbandon(t, x)
		incrWrite(t, selClipboard, newer, 0)
		incrFinish(t, x, incrStart(t, x), newer)
	}
}

// TestX11LateDeletionAfterSmallAnswer has the deletion of a chunk reach the
// owner after a request for a small value that uses the same property.
func TestX11LateDeletionAfterSmallAnswer(t *testing.T) {
	x11Ready(t)
	large, small := incrData(1_000_000), []byte("small")
	if _, err := x11WriteAll(context.Background(), selClipboard, []x11Payload{{incrTarget, large}, {"UTF8_STRING", small}}, 0); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"UTF8_STRING", "TARGETS"} {
		x := incrConn(t)
		prop := incrAbandon(t, x)
		atom, _ := x.intern(target)
		x.send(append(x11wire.ConvertSelection(x.win, x.atoms["CLIPBOARD"], atom, prop, x11wire.CurrentTime),
			x11wire.DeleteProperty(x.win, prop)...))
		x.seq++
		// The owner has seen the deletion once it has answered a later request.
		read, err := x11Read(context.Background(), selClipboard, "UTF8_STRING")
		incrCompare(t, read, err, small)
		if _, got, err := x.takeProperty(prop); err != nil || len(got) == 0 || len(got) > 100 {
			t.Errorf("%s = %d bytes, %v", target, len(got), err)
		}
	}
}

// TestX11TransferAcrossSequenceWrap has the owner send more than 1<<15 other
// requests during a transfer, so that sequence numbers from its start look newer.
func TestX11TransferAcrossSequenceWrap(t *testing.T) {
	x11Ready(t)
	setStallTimeout(t, 20*time.Second)
	large := incrData(1_000_000)
	incrWrite(t, selClipboard, large, 0)
	x, other := incrConn(t), incrConn(t)
	prop := incrStart(t, x)

	sel, _ := other.intern("CLIPBOARD")
	targets, _ := other.intern("TARGETS")
	const n = 1000 // each answer takes the owner two requests
	batch := bytes.Repeat(x11wire.ConvertSelection(other.win, sel, targets, targets, x11wire.CurrentTime), n)
	for range 17 {
		other.send(batch)
		for answers := 0; answers < n; {
			p, err := other.nextEvent()
			if err != nil {
				t.Fatal(err)
			}
			if p.EventCode() == x11wire.EventSelectionNotify {
				answers++
			}
		}
	}
	incrFinish(t, x, prop, large)
}

func TestX11ImmediateRequestsAgain(t *testing.T) {
	x11Ready(t)
	want := incrData(1_000_000)
	incrWrite(t, selClipboard, want, 0)
	x := incrConn(t)
	for range 3 {
		incrStart(t, x)
	}
	incrFinish(t, x, incrStart(t, x), want)
	for range 3 {
		incrAbandon(t, x)
	}
	prop := incrStart(t, x)

	// Several requests at once, before the owner has seen its own writes.
	const n = 5
	sel, target := x.atoms["CLIPBOARD"], x.atoms[incrTarget]
	var batch []byte
	for range n {
		batch = append(batch, x11wire.ConvertSelection(x.win, sel, target, prop, x11wire.CurrentTime)...)
	}
	x.send(batch)
	x.seq += n - 1
	for answers := 0; answers < n; {
		p, err := x.nextEvent()
		if err != nil {
			t.Fatal(err)
		}
		if p.EventCode() == x11wire.EventSelectionNotify {
			answers++
		}
	}
	incrFinish(t, x, prop, want)

	// A deletion that reaches the owner after the next request is about older
	// content, so it must not start the new transfer.
	for range 10 {
		incrStart(t, x)
		batch = append(x11wire.ConvertSelection(x.win, sel, target, prop, x11wire.CurrentTime),
			x11wire.DeleteProperty(x.win, prop)...)
		x.send(batch)
		x.seq++
		for {
			p, err := x.nextEvent()
			if err != nil {
				t.Fatal(err)
			}
			if p.EventCode() == x11wire.EventSelectionNotify {
				break
			}
		}
		incrFinish(t, x, prop, want)
	}
}

// TestX11SlowRequestor stays below the limit for every chunk and above it in total.
func TestX11SlowRequestor(t *testing.T) {
	x11Ready(t)
	setStallTimeout(t, 300*time.Millisecond)
	want := incrData(1_000_000)
	incrWrite(t, selClipboard, want, 0)
	x := incrConn(t)
	prop := incrStart(t, x)
	var got []byte
	for first := true; ; first = false {
		time.Sleep(150 * time.Millisecond)
		_, chunk, err := x.takeProperty(prop)
		if err != nil {
			t.Fatal(err)
		}
		if !first {
			if len(chunk) == 0 {
				break
			}
			got = append(got, chunk...)
		}
		for written := false; !written; {
			p, err := x.nextEvent()
			if err != nil {
				t.Fatal(err)
			}
			if p.EventCode() == x11EventPropertyNotify {
				_, deleted := x11PropertyNotify(p)
				written = !deleted
			}
		}
	}
	incrCompare(t, got, nil, want)
}

func TestX11LoopsWithParallelReads(t *testing.T) {
	x11Ready(t)
	for _, n := range []int{10, 1_000_000} {
		want := incrData(n)
		changed := incrWrite(t, selClipboard, want, 1)
		var wg sync.WaitGroup
		var served atomic.Int32
		for range 12 {
			wg.Go(func() {
				start := time.Now()
				got, err := x11Read(context.Background(), selClipboard, incrTarget)
				if got != nil {
					served.Add(1)
					incrCompare(t, got, err, want)
				} else if took := time.Since(start); err != nil || took > 2*time.Second {
					t.Errorf("refused read = %v after %v, want no error at once", err, took)
				}
			})
		}
		wg.Wait()
		if served.Load() != 1 {
			t.Errorf("%d reads of %d bytes got the data, want 1", served.Load(), n)
		}
		fired(t, changed, 5*time.Second)
	}
}

// TestX11ChannelAfterConnectionError checks that a lost X server ends the channel too.
func TestX11ChannelAfterConnectionError(t *testing.T) {
	client, server := net.Pipe()
	x := &x11conn{c: client, r: bufio.NewReader(client), stall: time.Second}
	server.Close()
	done := make(chan struct{}, 1)
	x.serveSelection(1, 2, nil, 0, done) // returns although nobody reads done
	fired(t, done, time.Second)
	closed(t, done, time.Second)
}
