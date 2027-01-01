//go:build linux && !android

package clipx

import (
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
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
	setFor(t, &useWayland, true)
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
