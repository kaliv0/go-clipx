//go:build linux && !android

package clipx

import (
	"encoding/binary"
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
	refuse := func(code byte) {
		p := packet(0, 32)
		p[1] = code
		c.Write(p)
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
				refuse(14) // BadIDChoice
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
				refuse(5) // BadAtom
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
				refuse(1) // BadRequest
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
