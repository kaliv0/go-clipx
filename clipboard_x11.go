// Copyright 2026 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

//go:build linux && !android

package clipx

// Pure-Go X11 CLIPBOARD selection backend. It speaks the X11 wire protocol
// (encoded/decoded by golang.design/x/x11) directly over the display socket, so
// it needs no Cgo, no libX11 headers at build time, and no libX11.so at runtime.

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	x11wire "golang.design/x/x11"
)

// errX11Request means the server refused one request, the connection still works.
var errX11Request = fmt.Errorf("%w: X11 request failed", errUnavailable)

// x11conn is a live connection to the X server.
type x11conn struct {
	c     net.Conn
	r     *bufio.Reader
	ids   *x11wire.IDGen
	root  uint32
	win   uint32
	atoms map[string]uint32
	limit *ioLimit
	seq   uint16 // last request sequence number sent (server counts from 1)

	maxData int              // most property bytes that fit in one ChangeProperty
	pending []x11wire.Packet // events that arrived while waiting for a reply

	// Used only by the goroutine serving a write.
	stall     time.Duration
	transfers map[x11Property]*x11Transfer
}

// x11Property is one property of one window.
type x11Property struct{ window, atom uint32 }

// x11Transfer is a running INCR transfer to a requestor.
type x11Transfer struct {
	target   uint32
	rest     []byte // not sent yet
	deadline time.Time

	last    uint16 // sequence number of the latest write to the property
	seen    bool   // the event for the latest write has arrived
	started bool   // the event for the first write has arrived
}

// send writes a request and returns the sequence number the server assigns it,
// so a later reply can be matched by sequence.
//
// While pastes are served, each piece of a request gets its own time limit, so
// that a slow connection works and a server that stopped reading does not block.
func (x *x11conn) send(req []byte) (uint16, error) {
	for piece := range slices.Chunk(req, 16<<10) {
		if x.stall > 0 {
			x.c.SetWriteDeadline(time.Now().Add(x.stall))
		}
		if _, err := x.c.Write(piece); err != nil {
			x.c.Close() // the server may have got half a request
			return 0, err
		}
	}
	x.seq++
	return x.seq, nil
}

// reply reads packets until it returns the reply matching seq. Events are kept
// for nextEvent. Packets for other sequence numbers are discarded; in
// particular, asynchronous X11 errors caused by earlier fire-and-forget
// requests (e.g. a requestor window that has gone away) are dropped rather than
// mistaken for this reply — the same reason a protocol error cannot crash the
// process (#61). An error whose sequence matches seq means this request itself
// failed. Only the reply itself counts as progress, piece by piece.
func (x *x11conn) reply(seq uint16) (x11wire.Packet, error) {
	for {
		hdr, err := x.r.Peek(32)
		if err != nil {
			return x11wire.Packet{}, err
		}
		var r io.Reader = x.r
		if hdr[0] <= 1 && binary.LittleEndian.Uint16(hdr[2:]) == seq { // an error or a reply
			r = progressReader{r, x.limit}
		}
		p, err := x11wire.ReadPacket(r)
		if err != nil {
			return x11wire.Packet{}, err
		}
		if p.IsEvent() {
			x.pending = append(x.pending, p)
			continue
		}
		if p.Sequence() != seq {
			continue
		}
		if p.IsError() {
			return x11wire.Packet{}, errX11Request
		}
		return p, nil
	}
}

// nextEvent returns the next event, first those that reply came across. X11
// errors are dropped, as in x11wire.NextEvent.
func (x *x11conn) nextEvent() (x11wire.Packet, error) {
	if len(x.pending) > 0 {
		p := x.pending[0]
		x.pending = x.pending[1:]
		return p, nil
	}
	for {
		// Peek leaves a half-received packet in the buffer when the deadline passes.
		if _, err := x.r.Peek(32); err != nil {
			return x11wire.Packet{}, err
		}
		p, err := x11wire.ReadPacket(x.r)
		if err != nil || p.IsEvent() {
			return p, err
		}
	}
}

// Wire helpers missing from golang.design/x/x11.
const (
	x11EventPropertyNotify = 28
	x11PropertyDeleted     = 1       // PropertyNotify state
	x11PropertyChangeMask  = 1 << 22 // event mask bit

	xfixesAllOwnerEvents = 7 // new owner, owner window destroyed, owner disconnected
)

// x11QueryExtension builds a QueryExtension request.
func x11QueryExtension(name string) []byte {
	padded := (len(name) + 3) &^ 3
	b := []byte{98, 0, byte(2 + padded/4), 0}
	b = binary.LittleEndian.AppendUint16(b, uint16(len(name)))
	b = append(append(b, 0, 0), name...)
	return append(b, make([]byte, padded-len(name))...)
}

// xfixesQueryVersion builds the XFIXES request that has to come before others.
// Selection events are in every version.
func xfixesQueryVersion(opcode byte) []byte {
	b := []byte{opcode, 0, 3, 0}
	b = binary.LittleEndian.AppendUint32(b, 1) // major
	return binary.LittleEndian.AppendUint32(b, 0)
}

// xfixesSelectOwnerEvents builds an XFIXES SelectSelectionInput request.
func xfixesSelectOwnerEvents(opcode byte, window, selAtom uint32) []byte {
	b := []byte{opcode, 2, 4, 0}
	b = binary.LittleEndian.AppendUint32(b, window)
	b = binary.LittleEndian.AppendUint32(b, selAtom)
	return binary.LittleEndian.AppendUint32(b, xfixesAllOwnerEvents)
}

// x11SelectEvents builds a ChangeWindowAttributes request that sets this
// client's event mask on the window.
func x11SelectEvents(window, mask uint32) []byte {
	b := []byte{2, 0, 4, 0} // opcode, unused, length in 4-byte units
	b = binary.LittleEndian.AppendUint32(b, window)
	b = binary.LittleEndian.AppendUint32(b, 1<<11) // CWEventMask
	return binary.LittleEndian.AppendUint32(b, mask)
}

// x11PropertyNotify decodes a PropertyNotify event.
func x11PropertyNotify(p x11wire.Packet) (prop x11Property, deleted bool) {
	return x11Property{
		window: binary.LittleEndian.Uint32(p.Raw[4:]),
		atom:   binary.LittleEndian.Uint32(p.Raw[8:]),
	}, p.Raw[16] == x11PropertyDeleted
}

// x11Dial connects to the display socket, trying the filesystem unix socket
// first, then the Linux abstract socket, then TCP.
func x11Dial(ctx context.Context, d x11wire.Display, limit *ioLimit) (net.Conn, error) {
	dialer := net.Dialer{Deadline: limit.next}
	if d.Net == "unix" {
		c, err := dialer.DialContext(ctx, "unix", d.Addr)
		if err == nil {
			return c, nil
		}
		return dialer.DialContext(ctx, "unix", "@/tmp/.X11-unix/X"+strconv.Itoa(d.Num))
	}
	return dialer.DialContext(ctx, d.Net, d.Addr)
}

// loadCookie reads the MIT-MAGIC-COOKIE-1 for the given display from
// $XAUTHORITY (or ~/.Xauthority). It returns ("", nil) when none applies, in
// which case we connect without authorization.
func loadCookie(displayNum int) (string, []byte) {
	path := os.Getenv("XAUTHORITY")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", nil
		}
		path = filepath.Join(home, ".Xauthority")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil
	}
	entries, err := x11wire.ParseXauthority(b)
	if err != nil {
		return "", nil
	}
	host, _ := os.Hostname()
	return x11wire.ChooseCookie(entries, displayNum, host)
}

// x11Handshake performs the connection setup over an already-dialed socket.
func x11Handshake(c net.Conn, name string, data []byte) (*bufio.Reader, x11wire.Setup, error) {
	if _, err := c.Write(x11wire.SetupRequest(name, data)); err != nil {
		return nil, x11wire.Setup{}, err
	}
	r := bufio.NewReader(c)
	s, err := x11wire.ReadSetup(r)
	return r, s, err
}

// x11DialDisplay dials the display and authenticates, returning a connection
// with no window yet. Splitting this from window creation lets x11Test check
// reachability without churning a window resource on the server.
//
// The connection setup is retried a few times: under rapid connect/disconnect
// churn the X server can reset a connection mid-handshake ("connection reset by
// peer"). The original cgo backend tolerated the same transient by retrying
// XOpenDisplay many times. All attempts share one time limit.
func x11DialDisplay(ctx context.Context, idle time.Duration) (*x11conn, error) {
	d, err := x11wire.ParseDisplay(os.Getenv("DISPLAY"))
	if err != nil {
		return nil, errUnavailable
	}
	name, data := loadCookie(d.Num)

	limit := newIOLimit(ctx, idle, ioDeadline(ctx))
	for range 10 {
		x, err := x11dialOnce(ctx, d, name, data, limit)
		if err == nil {
			return x, nil
		}
		if ctx.Err() != nil || !time.Now().Before(limit.next) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	limit.stop()
	return nil, errUnavailable
}

// x11dialOnce makes one connection-setup attempt, falling back to no
// authorization (common for local unix sockets) if the cookie is rejected.
func x11dialOnce(ctx context.Context, d x11wire.Display, name string, data []byte, limit *ioLimit) (*x11conn, error) {
	c, err := x11Dial(ctx, d, limit)
	if err != nil {
		return nil, err
	}
	limit.attach(c.SetDeadline)
	r, setup, err := x11Handshake(c, name, data)
	if err != nil {
		c.Close()
		if name == "" {
			return nil, err
		}
		if c, err = x11Dial(ctx, d, limit); err != nil {
			return nil, err
		}
		limit.attach(c.SetDeadline)
		if r, setup, err = x11Handshake(c, "", nil); err != nil {
			c.Close()
			return nil, err
		}
	}
	limit.progress()
	// The server gives a new connection the ids of a closed one. Starting at a
	// random id keeps late answers to a timed-out read away from this window.
	setup.IDBase |= rand.Uint32() << 4 & setup.IDMask
	return &x11conn{
		c: c, r: r, ids: x11wire.NewIDGen(setup), root: setup.Root, atoms: map[string]uint32{}, limit: limit,
		// The length counts 4-byte units, 4096 is the protocol minimum, 24 is the ChangeProperty header.
		maxData: max(int(setup.MaxReqLen), 4096)*4 - 24,
	}, nil
}

// x11Connect dials, authenticates, and creates the 1x1 window used to own or
// request the selection. The time limit of the call starts here.
func x11Connect(ctx context.Context) (*x11conn, error) {
	x, err := x11DialDisplay(ctx, ioIdleTimeout)
	if err != nil {
		return nil, err
	}
	if err := x.createWindow(); err != nil {
		x.Close()
		return nil, err
	}
	return x, nil
}

// createWindow creates x.win and confirms it succeeded, retrying with a fresh
// resource id if the server rejects the id. The X server may hand a new
// connection the same resource-id base a just-closed connection used; creating
// a window with an id the server has not yet reaped yields BadIDChoice. A
// GetInputFocus sync surfaces that asynchronous error so we can retry.
func (x *x11conn) createWindow() error {
	for range 8 {
		x.win = x.ids.Next()
		if err := x.confirm(x11wire.CreateWindow(x.win, x.root)); err == nil {
			return nil
		} else if err != errX11Request {
			break
		}
	}
	return errUnavailable
}

// confirm sends a request that has no reply and waits until the server has
// processed it. It returns errX11Request if the server refused the request.
func (x *x11conn) confirm(req []byte) error {
	seq, err := x.send(req)
	if err != nil {
		return err
	}
	syncSeq, err := x.send(x11wire.GetInputFocus())
	if err != nil {
		return err
	}
	var refused error
	for {
		p, err := x11wire.ReadPacket(x.r)
		switch {
		case err != nil:
			return err
		case p.IsEvent():
			x.pending = append(x.pending, p)
		case p.IsError() && p.Sequence() == seq:
			refused = errX11Request
		case p.Sequence() == syncSeq:
			x.limit.progress()
			return refused
		}
	}
}

func (x *x11conn) Close() error {
	x.limit.stop()
	return x.c.Close()
}

// intern resolves an atom name to its id, caching the result.
func (x *x11conn) intern(name string) (uint32, error) {
	if a, ok := x.atoms[name]; ok {
		return a, nil
	}
	seq, err := x.send(x11wire.InternAtom(name, false))
	if err != nil {
		return 0, err
	}
	p, err := x.reply(seq)
	if err != nil {
		return 0, err
	}
	a := p.Atom()
	x.atoms[name] = a
	return a, nil
}

// x11Test verifies that the X server can be reached. Used by initialize. It
// only dials and authenticates; it does not create a window, to avoid churning
// a server resource on every Init.
func x11Test() error {
	c, err := x11DialDisplay(context.Background(), ioTotalTimeout)
	if err != nil {
		return err
	}
	c.Close()
	return nil
}

// selectionOwner returns the window that owns the selection, 0 if none does. An
// unowned selection has no one to answer a ConvertSelection, so the request is
// simply never replied to; asking the server costs one round trip and turns a
// read-deadline wait into an immediate empty result.
func (x *x11conn) selectionOwner(selAtom uint32) (uint32, error) {
	seq, err := x.send(x11wire.GetSelectionOwner(selAtom))
	if err != nil {
		return 0, err
	}
	p, err := x.reply(seq)
	if err != nil {
		return 0, err
	}
	return p.SelectionOwner(), nil
}

// x11Owner asks for the window that owns sel, which works even if its app hangs.
func x11Owner(ctx context.Context, sel selection) (uint32, error) {
	x, err := x11Connect(ctx)
	if err != nil {
		return 0, errUnavailable
	}
	defer x.Close()
	selAtom, err := x.intern(x11SelectionAtom(sel))
	if err != nil {
		return 0, err
	}
	return x.selectionOwner(selAtom)
}

// x11Settle is the wait between an owner event and the read. On GNOME one copy can cause two
// events 0.2 ms apart, and the second must not look like another app's copy.
const x11Settle = 5 * time.Millisecond

// x11Events tells Watch when to read a selection. It has its own connection that
// only listens, so a late answer to a read cannot be taken for the next copy.
type x11Events struct {
	ctx context.Context
	sel selection

	x       *x11conn // nil while there is no connection that reports events
	selAtom uint32
	code    byte // of the owner event
	poll    bool // the server cannot report events
	changed bool // an owner event arrived that wait has not returned yet
}

// listen connects and subscribes to the owner events. Without XFIXES it selects
// polling, and after any other failure wait calls it again.
func (e *x11Events) listen() {
	x, err := x11Connect(e.ctx)
	if err != nil {
		return
	}
	e.x = x
	if err := e.subscribe(); err != nil {
		e.poll = errors.Is(err, errX11Request)
		e.close()
	}
}

func (e *x11Events) subscribe() error {
	seq, err := e.x.send(x11QueryExtension("XFIXES"))
	if err != nil {
		return err
	}
	p, err := e.x.reply(seq)
	if err != nil {
		return err
	}
	if p.Raw[8] == 0 {
		return errX11Request // the server does not have it
	}
	opcode := p.Raw[9]
	e.code = p.Raw[10]
	if seq, err = e.x.send(xfixesQueryVersion(opcode)); err != nil {
		return err
	}
	if _, err := e.x.reply(seq); err != nil {
		return err
	}
	if e.selAtom, err = e.x.intern(x11SelectionAtom(e.sel)); err != nil {
		return err
	}
	if err := e.x.confirm(xfixesSelectOwnerEvents(opcode, e.x.win, e.selAtom)); err != nil {
		return err
	}
	return e.unlimit()
}

// unlimit ends the time limit of the connection, as the next copy may take any
// time. Closing the connection when ctx is done unblocks nextEvent.
func (e *x11Events) unlimit() error {
	if err := e.x.limit.clear(); err != nil {
		return err
	}
	c := e.x.c
	e.x.limit.stop = context.AfterFunc(e.ctx, func() { c.Close() })
	return nil
}

func (e *x11Events) close() {
	if e.x != nil {
		e.x.Close()
		e.x = nil
	}
}

// wait blocks until the selection should be read: after an owner event, which it
// reports, after retry if that is not 0, when the connection is lost, or if there
// is none, at the next poll or attempt to connect.
func (e *x11Events) wait(retry time.Duration) (changed bool) {
	if e.x == nil {
		interval := wlReconnectInterval
		if e.poll {
			interval = watchInterval
		}
		select {
		case <-e.ctx.Done():
			return false
		case <-time.After(interval):
		}
		if !e.poll {
			e.listen()
		}
		return false
	}
	var deadline time.Time
	if retry > 0 {
		deadline = time.Now().Add(retry)
	}
	e.x.c.SetReadDeadline(deadline)
	for !e.changed {
		p, err := e.x.nextEvent()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return false
		}
		if err != nil {
			e.close()
			return false
		}
		e.changed = p.EventCode() == e.code
	}
	e.changed = false
	return true
}

// sync waits for the events of everything that happened so far and sets changed
// if the owner did. The connection is closed if that fails.
func (e *x11Events) sync() {
	if e.x == nil {
		return
	}
	e.x.limit.stop()
	e.x.limit = newIOLimit(e.ctx, ioIdleTimeout, ioDeadline(e.ctx))
	e.x.limit.attach(e.x.c.SetDeadline)
	_, err := e.x.selectionOwner(e.selAtom)
	if err == nil {
		err = e.unlimit()
	}
	if err != nil {
		e.close()
		return
	}
	for _, p := range e.x.pending {
		e.changed = e.changed || p.EventCode() == e.code
	}
	e.x.pending = nil
}

// x11SelectionAtom names the X11 selection a Format operation acts on. X11
// selections are a general mechanism and CLIPBOARD is only one atom, so reaching
// the primary selection is a matter of naming a different one — everything else,
// ownership included, is identical.
func x11SelectionAtom(sel selection) string {
	if sel == selPrimary {
		return "PRIMARY"
	}
	return "CLIPBOARD"
}

// x11Read reads the CLIPBOARD selection in the given target format.
func x11Read(ctx context.Context, sel selection, target string) ([]byte, error) {
	return x11ReadSelection(ctx, x11SelectionAtom(sel), target)
}

// x11ReadSelection reads one target from the named selection.
func x11ReadSelection(ctx context.Context, selName, target string) ([]byte, error) {
	x, err := x11Connect(ctx)
	if err != nil {
		return nil, errUnavailable
	}
	defer x.Close()

	v, err := x.readTarget(selName, target)
	if err != nil {
		return nil, errUnavailable
	}
	if len(v) == 0 {
		// An empty property reads back as nil, matching the historical cgo
		// behavior (and Read's documented "returns nil when absent").
		return nil, nil
	}
	return v, nil
}

// readTarget asks the owner of the named selection for one target and returns
// its bytes, or nil if nobody owns the selection or the owner refuses.
func (x *x11conn) readTarget(selName, target string) ([]byte, error) {
	prop, err := x.convert(selName, target)
	if err != nil || prop == x11wire.None {
		return nil, err
	}
	typ, v, err := x.takeProperty(prop)
	if err != nil {
		return nil, err
	}
	incr, err := x.intern("INCR")
	if err != nil {
		return nil, err
	}
	if typ == incr {
		return x.readIncr(prop, v)
	}
	return v, nil
}

// convert has the selection owner store the target in a property of x.win and
// returns that property, or None if there is nothing to read.
func (x *x11conn) convert(selName, target string) (uint32, error) {
	selAtom, e1 := x.intern(selName)
	prop, e2 := x.intern("GOLANG_DESIGN_DATA")
	tgt, e3 := x.intern(target)
	if e1 != nil || e2 != nil || e3 != nil {
		return 0, errUnavailable
	}

	// A selection nobody owns answers nothing at all — the server sends no
	// SelectionNotify — so a ConvertSelection would sit until the read deadline.
	// That is the ordinary state of PRIMARY until the user selects something
	// with the mouse, and of CLIPBOARD before anything is copied, so ask first.
	if owner, err := x.selectionOwner(selAtom); err != nil || owner == 0 {
		return x11wire.None, err
	}

	// A large value arrives in chunks, each announced by a PropertyNotify.
	if _, err := x.send(x11SelectEvents(x.win, x11PropertyChangeMask)); err != nil {
		return 0, err
	}
	if _, err := x.send(x11wire.ConvertSelection(x.win, selAtom, tgt, prop, x11wire.CurrentTime)); err != nil {
		return 0, err
	}
	for {
		p, err := x.nextEvent()
		if err != nil {
			return 0, err
		}
		if p.EventCode() != x11wire.EventSelectionNotify {
			continue
		}
		if n := p.SelectionNotify(); n.Selection == selAtom && n.Target == tgt {
			x.limit.progress()
			return n.Property, nil // None if not available in this format
		}
	}
}

// takeProperty reads and deletes a property of x.win. The type is None if the
// property does not exist.
func (x *x11conn) takeProperty(prop uint32) (typ uint32, v []byte, err error) {
	seq, err := x.send(x11wire.GetProperty(true, x.win, prop, 0, 0, 0xffffffff))
	if err != nil {
		return 0, nil, err
	}
	p, err := x.reply(seq)
	if err != nil {
		return 0, nil, err
	}
	return binary.LittleEndian.Uint32(p.Raw[8:]), p.PropertyValue(), nil
}

// readIncr collects the chunks of an INCR transfer (ICCCM 2.7.2). The owner
// writes the next one each time the property is deleted, and an empty one ends
// the transfer. sizeHint is the INCR property itself, a lower bound of the size.
func (x *x11conn) readIncr(prop uint32, sizeHint []byte) ([]byte, error) {
	var buf []byte
	for {
		p, err := x.nextEvent()
		if err != nil {
			return nil, err
		}
		if p.EventCode() != x11EventPropertyNotify {
			continue
		}
		if changed, deleted := x11PropertyNotify(p); deleted || changed.atom != prop {
			continue
		}
		typ, chunk, err := x.takeProperty(prop)
		if err != nil {
			return nil, err
		}
		if typ == x11wire.None {
			continue // already taken, this is not the empty chunk that ends the transfer
		}
		if typ == x.atoms["INCR"] {
			return nil, errUnavailable // another transfer has replaced this one
		}
		if len(chunk) > 0 {
			buf = append(buf, chunk...)
			continue
		}
		// xclip announces no size at all.
		if len(sizeHint) >= 4 && uint64(len(buf)) < uint64(binary.LittleEndian.Uint32(sizeHint)) {
			return nil, errUnavailable
		}
		return buf, nil
	}
}

// atomName resolves an atom id to its string name via GetAtomName.
func (x *x11conn) atomName(atom uint32) (string, error) {
	seq, err := x.send(x11wire.GetAtomName(atom))
	if err != nil {
		return "", err
	}
	p, err := x.reply(seq)
	if err != nil {
		return "", err
	}
	return p.AtomName(), nil
}

// x11Targets returns the target names the current CLIPBOARD selection advertises
// (via the TARGETS target), or nil if the clipboard is empty. The TARGETS
// property is a list of 4-byte atom ids, each resolved back to its name.
func x11Targets(ctx context.Context, sel selection) ([]string, error) {
	return x11TargetsOf(ctx, x11SelectionAtom(sel))
}

// x11TargetsOf lists the targets the named selection advertises.
func x11TargetsOf(ctx context.Context, selName string) ([]string, error) {
	x, err := x11Connect(ctx)
	if err != nil {
		return nil, errUnavailable
	}
	defer x.Close()

	atoms, err := x.readTarget(selName, "TARGETS") // ATOM list, 4 bytes each
	if err != nil {
		return nil, errUnavailable
	}
	names := make([]string, 0, len(atoms)/4)
	for i := 0; i+4 <= len(atoms); i += 4 {
		name, err := x.atomName(binary.LittleEndian.Uint32(atoms[i:]))
		if err != nil && err != errX11Request {
			return nil, errUnavailable // a shorter list could hide the sensitive marker
		}
		if name == "" {
			continue // the owner listed an atom that does not exist
		}
		names = append(names, name)
	}
	return names, nil
}

// x11EnumerateFormats maps the advertised TARGETS to Format tokens, registering
// custom MIME types on demand.
func x11EnumerateFormats(ctx context.Context, sel selection) []Format {
	names, err := x11Targets(ctx, sel)
	if err != nil {
		return nil
	}
	out := make([]Format, 0, len(names))
	for _, n := range names {
		if f, ok := x11FormatForTarget(n); ok {
			out = append(out, f)
		}
	}
	return out
}

// x11FormatForTarget maps an X11 target/atom name to a Format: the common text
// atoms to FmtText, image/png to FmtImage, text/uri-list to FmtFiles, any other
// MIME-shaped name (one that contains '/') to a registered custom format. X11
// meta-targets such as TARGETS, MULTIPLE and TIMESTAMP have no '/', so they are
// ignored.
//
// A name a built-in already claims must be matched here before the custom
// branch, or the same clipboard data would be reachable under two tokens with
// different contracts — the built-in's, which may transcode, and a registered
// one, which promises the bytes verbatim. Enumeration is a separate path from
// x11TargetFor, so a new built-in has to be added in both.
func x11FormatForTarget(name string) (Format, bool) {
	switch name {
	case "UTF8_STRING", "STRING", "TEXT", "text/plain", "text/plain;charset=utf-8":
		return FmtText, true
	case "image/png":
		return FmtImage, true
	case "text/uri-list":
		return FmtFiles, true
	}
	if strings.Contains(name, "/") {
		return Register(name), true
	}
	return 0, false
}

// x11TargetFor returns the selection target atom name a format is served under.
// On X11 a MIME type is used directly as the target atom, so only the built-ins
// need translating.
func x11TargetFor(t Format) (string, bool) {
	switch t {
	case FmtText:
		return "UTF8_STRING", true
	case FmtImage:
		return "image/png", true
	case FmtFiles:
		// text/uri-list is both the target atom other applications use and
		// this format's portable encoding, so no conversion is needed here.
		return "text/uri-list", true
	default:
		return formatMIME(t)
	}
}

// x11WritePayloads resolves items to their selection targets and takes
// ownership serving all of them. It is the X11 half of writeAll.
func x11WritePayloads(ctx context.Context, sel selection, items []Item) (<-chan struct{}, error) {
	payloads := make([]x11Payload, 0, len(items))
	// Two different tokens can resolve to the same target — FmtImage and
	// Register("image/png") are both image/png — and TARGETS should advertise
	// each atom once. The earlier item keeps it, matching the caller's order.
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		target, ok := x11TargetFor(it.Format)
		if !ok {
			return nil, errUnsupported
		}
		if seen[target] {
			continue
		}
		seen[target] = true
		payloads = append(payloads, x11Payload{target: target, buf: it.Bytes})
	}
	return x11WriteAll(ctx, sel, payloads)
}

// x11Target is one advertised selection target: the atom a requestor asks for,
// and the bytes served in reply.
type x11Target struct {
	atom uint32
	buf  []byte
}

// x11Payload is one representation to advertise, named by its target string.
type x11Payload struct {
	target string
	buf    []byte
}

// x11WriteAll takes ownership of the CLIPBOARD selection once and serves every
// payload from it, advertising them all through TARGETS (#151). X11 selection
// ownership is inherently multi-target — a requestor names the target it wants —
// so publishing several representations is one owner with a longer list, not
// several owners racing for the selection.
//
// It serves requestors until ownership is lost (another writer overwrites it).
// The returned channel gets its value on that loss and is closed once running
// transfers are finished, matching the documented contract.
func x11WriteAll(ctx context.Context, sel selection, payloads []x11Payload) (<-chan struct{}, error) {
	x, err := x11Connect(ctx)
	if err != nil {
		return nil, errUnavailable
	}

	selAtom, e1 := x.intern(x11SelectionAtom(sel))
	targets, e2 := x.intern("TARGETS")
	_, e3 := x.intern("INCR") // for startTransfer
	if e1 != nil || e2 != nil || e3 != nil {
		x.Close()
		return nil, errUnavailable
	}
	tgts := make([]x11Target, 0, len(payloads))
	for _, p := range payloads {
		atom, err := x.intern(p.target)
		if err != nil {
			x.Close()
			return nil, errUnavailable
		}
		tgts = append(tgts, x11Target{atom: atom, buf: p.buf})
	}

	if _, err := x.send(x11wire.SetSelectionOwner(x.win, selAtom, x11wire.CurrentTime)); err != nil {
		x.Close()
		return nil, errUnavailable
	}
	gseq, err := x.send(x11wire.GetSelectionOwner(selAtom))
	if err != nil {
		x.Close()
		return nil, errUnavailable
	}
	p, err := x.reply(gseq)
	if err != nil || p.SelectionOwner() != x.win {
		x.Close()
		return nil, errUnavailable
	}

	// Ownership lasts until someone else copies, so ctx and its limit end here.
	if err := x.limit.clear(); err != nil {
		x.Close()
		return nil, errUnavailable
	}
	x.stall = pasteStallTimeout
	x.transfers = map[x11Property]*x11Transfer{}
	done := make(chan struct{}, 1)
	go func() {
		defer x.Close()
		x.serveSelection(selAtom, targets, tgts, done)
	}()
	return done, nil
}

// serveSelection runs the owner event loop, answering selection requests until
// a SelectionClear (ownership lost) or a connection error. Large transfers that
// are still running then are finished first, unless they stall.
//
// It sends one value to done as soon as another writer takes the selection. It
// closes done once no transfer is running, so that a program can exit without
// cutting one off.
func (x *x11conn) serveSelection(sel, targets uint32, tgts []x11Target, done chan<- struct{}) {
	signal := sync.OnceFunc(func() { done <- struct{}{} })
	defer close(done)
	defer signal()

	owned := true
	for ; owned || len(x.transfers) > 0; x.dropStalled() {
		p, err := x.nextEvent()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			continue
		}
		if err != nil {
			return
		}
		switch p.EventCode() {
		case x11wire.EventSelectionClear:
			owned = false
			signal()
		case x11EventPropertyNotify:
			if prop, deleted := x11PropertyNotify(p); deleted {
				x.sendChunk(prop)
			} else {
				x.propertyWritten(prop, p.Sequence())
			}
		case x11wire.EventSelectionRequest:
			req := p.SelectionRequest()
			if req.Selection != sel || !owned {
				continue
			}
			x.answerSelectionRequest(req, targets, tgts)
		}
	}
	// The last reply has been written to the socket but not necessarily
	// processed by the server, and returning here closes the connection.
	// Round-trip first: tearing down the connection with the ChangeProperty and
	// SelectionNotify still in flight loses them, and the requestor then waits
	// for a notify that never comes — which is a read that hangs until its
	// deadline rather than one that comes back empty.
	x.c.SetReadDeadline(time.Now().Add(x.stall))
	if seq, err := x.send(x11wire.GetSelectionOwner(sel)); err == nil {
		x.reply(seq)
	}
}

// startTransfer announces a value that does not fit in one request (ICCCM
// 2.7.2). The chunks follow from sendChunk.
func (x *x11conn) startTransfer(req x11wire.SelectionRequestEvent, t x11Target) {
	x.send(x11SelectEvents(req.Requestor, x11PropertyChangeMask))
	size := binary.LittleEndian.AppendUint32(nil, uint32(len(t.buf)))
	seq, _ := x.send(x11wire.ChangeProperty(req.Requestor, req.Property, x.atoms["INCR"], 32, size))
	x.transfers[x11Property{req.Requestor, req.Property}] = &x11Transfer{
		target: t.atom, rest: t.buf, deadline: time.Now().Add(x.stall), last: seq,
	}
}

// propertyWritten ends the transfer to prop if the write was not one of its
// own: the requestor has given up on it and uses the property for another paste.
// An event carries the number of the last request the server has processed, so
// our own write is the first event with the number of that request.
func (x *x11conn) propertyWritten(prop x11Property, seq uint16) {
	t, ok := x.transfers[prop]
	switch {
	case !ok:
	case seq == t.last && !t.seen:
		t.seen, t.started = true, true
	case t.started: // events before that are older than the transfer
		x.endTransfer(prop)
	}
}

// sendChunk writes the next chunk of the transfer to prop, if there is one. The
// chunk after the last byte is empty and ends the transfer.
func (x *x11conn) sendChunk(prop x11Property) {
	t, ok := x.transfers[prop]
	if !ok || !t.seen { // unseen means that something older was deleted
		return
	}
	chunk := t.rest[:min(len(t.rest), x.maxData)]
	t.last, _ = x.send(x11wire.ChangeProperty(prop.window, prop.atom, t.target, 8, chunk))
	if len(chunk) == 0 {
		x.endTransfer(prop)
		return
	}
	t.seen = false
	t.rest = t.rest[len(chunk):]
	t.deadline = time.Now().Add(x.stall)
}

// endTransfer forgets the transfer to prop, if there is one, and stops watching
// the window after its last.
func (x *x11conn) endTransfer(prop x11Property) {
	if _, ok := x.transfers[prop]; !ok {
		return
	}
	delete(x.transfers, prop)
	for other := range x.transfers {
		if other.window == prop.window {
			return
		}
	}
	x.send(x11SelectEvents(prop.window, 0))
}

// dropStalled ends the transfers without progress, which includes those whose
// window is gone, and wakes the next read when another one could stall.
func (x *x11conn) dropStalled() {
	var next time.Time
	for prop, t := range x.transfers {
		if !time.Now().Before(t.deadline) {
			x.endTransfer(prop)
		} else if next.IsZero() || t.deadline.Before(next) {
			next = t.deadline
		}
	}
	x.c.SetReadDeadline(next)
}

// answerSelectionRequest replies to one SelectionRequest.
func (x *x11conn) answerSelectionRequest(req x11wire.SelectionRequestEvent, targets uint32, tgts []x11Target) {
	notify := x11wire.SelectionNotify{
		Time:      req.Time,
		Requestor: req.Requestor,
		Selection: req.Selection,
		Target:    req.Target,
		Property:  req.Property,
	}
	served := false
	prop := x11Property{req.Requestor, req.Property}
	switch req.Target {
	case targets:
		// Advertise the supported targets so correct clients re-request the
		// data in a format we serve (#60). They are listed in the order the
		// caller gave them, which is the order to prefer them in.
		atoms := make([]uint32, 0, len(tgts)+1)
		atoms = append(atoms, targets)
		for _, t := range tgts {
			atoms = append(atoms, t.atom)
		}
		x.endTransfer(prop) // or a late deletion would put a chunk over this answer
		x.send(x11wire.ChangeProperty(req.Requestor, req.Property,
			x11wire.AtomATOM, 32, x11wire.AtomList(atoms...)))
	default:
		for _, t := range tgts {
			if req.Target == t.atom {
				if len(t.buf) <= x.maxData {
					x.endTransfer(prop)
					x.send(x11wire.ChangeProperty(req.Requestor, req.Property, t.atom, 8, t.buf))
				} else {
					x.startTransfer(req, t)
				}
				served = true
				break
			}
		}
		if !served {
			notify.Property = x11wire.None // refuse unsupported target
		}
	}
	x.send(x11wire.SendSelectionNotify(notify))
}

// x11SensitiveTarget marks content as sensitive on X11 and Wayland. Its value
// is "secret"; nothing sets it for anything else.
const x11SensitiveTarget = "x-kde-passwordManagerHint"

// x11Sensitive reports whether the selection advertises the target that marks
// content as sensitive (see Sensitive).
func x11Sensitive(ctx context.Context, sel selection) (bool, error) {
	names, err := x11Targets(ctx, sel)
	if err != nil {
		return false, err
	}
	return containsAny(names, x11SensitiveTarget), nil
}
