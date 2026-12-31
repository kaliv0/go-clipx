// Copyright 2026 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

//go:build linux && !android

package clipx

// This file implements a native Wayland clipboard backend. It speaks the Wayland
// protocol directly over the unix socket in pure Go — no Cgo, no libwayland — and
// reads, writes and watches through the compositor's data-control manager.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// wlDisplayID is the well-known object id of the wl_display singleton; every
// Wayland connection starts with it.
const wlDisplayID = 1

// wlGlobal is an entry advertised by wl_registry.global.
type wlGlobal struct {
	name    uint32
	version uint32
}

// dataControlManagers lists the data-control manager interfaces we understand,
// in order of preference. ext-data-control-v1 is the standardized successor to
// the wlroots-specific zwlr_data_control_manager_v1; we accept either.
var dataControlManagers = []string{
	"ext_data_control_manager_v1",
	"zwlr_data_control_manager_v1",
}

// waylandSocketPath returns the absolute path to the Wayland display socket,
// or "" if the process is not in a Wayland session.
func waylandSocketPath() string {
	disp := os.Getenv("WAYLAND_DISPLAY")
	if disp == "" {
		return ""
	}
	if filepath.IsAbs(disp) {
		return disp
	}
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, disp)
}

// wlConn is a minimal Wayland protocol connection. It buffers incoming bytes
// and any file descriptors received as ancillary data (SCM_RIGHTS), so that an
// event carrying an fd (e.g. data_source.send) can be paired with it.
type wlConn struct {
	c      *net.UnixConn
	nextID uint32
	rbuf   []byte
	fds    []int
	// primary reports whether the bound data-control manager carries the
	// primary selection (see dataControlBind).
	primary bool
	limit   *ioLimit // from the ctx it was opened with, until it is cleared
}

// wlConnect dials the Wayland display socket.
// I/O on it fails once deadline has passed, after idle without progress or when ctx is done.
func wlConnect(ctx context.Context, idle time.Duration, deadline time.Time) (*wlConn, error) {
	p := waylandSocketPath()
	if p == "" {
		return nil, errUnavailable
	}
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: p, Net: "unix"})
	if err != nil {
		return nil, err
	}
	limit := newIOLimit(ctx, idle, deadline)
	limit.attach(c.SetDeadline)
	// Object ids 1.. are allocated by the client; 1 is wl_display.
	return &wlConn{c: c, nextID: wlDisplayID + 1, limit: limit}, nil
}

// Close also closes unclaimed fds, as the requestor at the other end waits for EOF.
func (w *wlConn) Close() error {
	w.limit.stop()
	for _, fd := range w.fds {
		syscall.Close(fd)
	}
	w.fds = nil
	return w.c.Close()
}

// newID allocates a fresh client-side object id.
func (w *wlConn) newID() uint32 {
	id := w.nextID
	w.nextID++
	return id
}

// request sends a Wayland request for objID with the given opcode and an
// already-encoded argument payload.
func (w *wlConn) request(objID uint32, opcode uint16, payload []byte) error {
	size := 8 + len(payload)
	if size > 0xffff {
		return fmt.Errorf("wayland: message too large (%d bytes)", size)
	}
	msg := make([]byte, size)
	binary.LittleEndian.PutUint32(msg[0:], objID)
	binary.LittleEndian.PutUint32(msg[4:], uint32(size)<<16|uint32(opcode))
	copy(msg[8:], payload)
	_, err := w.c.Write(msg)
	return err
}

// fill reads one batch from the socket, accumulating message bytes and any
// file descriptors delivered as ancillary data.
func (w *wlConn) fill() error {
	var p [4096]byte
	var oob [256]byte
	n, oobn, _, _, err := w.c.ReadMsgUnix(p[:], oob[:])
	if err != nil {
		return err
	}
	if n > 0 {
		w.rbuf = append(w.rbuf, p[:n]...)
	}
	if oobn > 0 {
		if scms, err := syscall.ParseSocketControlMessage(oob[:oobn]); err == nil {
			for i := range scms {
				if fds, err := syscall.ParseUnixRights(&scms[i]); err == nil {
					w.fds = append(w.fds, fds...)
				}
			}
		}
	}
	return nil
}

// readEvent reads a single event: the sender object id, the opcode, and the
// (header-stripped) body. File descriptors carried alongside are queued and
// retrieved with nextFd.
func (w *wlConn) readEvent() (objID uint32, opcode uint16, body []byte, err error) {
	for len(w.rbuf) < 8 {
		if err := w.fill(); err != nil {
			return 0, 0, nil, err
		}
	}
	objID = binary.LittleEndian.Uint32(w.rbuf[0:])
	word := binary.LittleEndian.Uint32(w.rbuf[4:])
	size := int(word >> 16)
	opcode = uint16(word & 0xffff)
	if size < 8 {
		return 0, 0, nil, fmt.Errorf("wayland: invalid message size %d", size)
	}
	for len(w.rbuf) < size {
		if err := w.fill(); err != nil {
			return 0, 0, nil, err
		}
	}
	body = make([]byte, size-8)
	copy(body, w.rbuf[8:size])
	rest := make([]byte, len(w.rbuf)-size)
	copy(rest, w.rbuf[size:])
	w.rbuf = rest
	return objID, opcode, body, nil
}

// nextFd dequeues the next received file descriptor, if any.
func (w *wlConn) nextFd() (int, bool) {
	if len(w.fds) == 0 {
		return -1, false
	}
	fd := w.fds[0]
	w.fds = w.fds[1:]
	return fd, true
}

// wlString decodes a length-prefixed, NUL-terminated, 32-bit-padded Wayland
// string starting at off, returning the string and the offset just past it.
func wlString(body []byte, off int) (string, int, error) {
	if off+4 > len(body) {
		return "", 0, io.ErrUnexpectedEOF
	}
	n := int(binary.LittleEndian.Uint32(body[off:]))
	off += 4
	padded := (n + 3) &^ 3
	if n == 0 || off+padded > len(body) {
		return "", 0, io.ErrUnexpectedEOF
	}
	s := string(body[off : off+n-1]) // strip trailing NUL
	return s, off + padded, nil
}

// wlListGlobals connects, asks the registry for the advertised globals, and
// returns them keyed by interface name. It uses a wl_display.sync barrier to
// know when all globals have been delivered.
func wlListGlobals() (map[string]wlGlobal, error) {
	ctx := context.Background()
	w, err := wlConnect(ctx, ioTotalTimeout, ioDeadline(ctx))
	if err != nil {
		return nil, err
	}
	defer w.Close()

	// wl_display.get_registry(new_id) — opcode 1.
	registryID := w.newID()
	arg := make([]byte, 4)
	binary.LittleEndian.PutUint32(arg, registryID)
	if err := w.request(wlDisplayID, 1, arg); err != nil {
		return nil, err
	}

	// wl_display.sync(callback new_id) — opcode 0; the callback's done event
	// marks the end of the initial registry burst.
	callbackID := w.newID()
	binary.LittleEndian.PutUint32(arg, callbackID)
	if err := w.request(wlDisplayID, 0, arg); err != nil {
		return nil, err
	}

	globals := make(map[string]wlGlobal)
	for {
		obj, opcode, body, err := w.readEvent()
		if err != nil {
			return nil, err
		}
		switch {
		case obj == wlDisplayID && opcode == 0:
			// wl_display.error(object_id, code, message)
			return nil, wlDisplayError(body)
		case obj == registryID && opcode == 0:
			// wl_registry.global(name, interface, version)
			if len(body) < 4 {
				continue
			}
			name := binary.LittleEndian.Uint32(body[0:])
			iface, off, err := wlString(body, 4)
			if err != nil || off+4 > len(body) {
				continue
			}
			version := binary.LittleEndian.Uint32(body[off:])
			globals[iface] = wlGlobal{name: name, version: version}
		case obj == callbackID && opcode == 0:
			// wl_callback.done — registry enumeration complete.
			return globals, nil
		}
	}
}

// wlDisplayError formats a wl_display.error event body for diagnostics.
func wlDisplayError(body []byte) error {
	if len(body) < 8 {
		return fmt.Errorf("wayland: protocol error")
	}
	code := binary.LittleEndian.Uint32(body[4:])
	msg, _, err := wlString(body, 8)
	if err != nil {
		return fmt.Errorf("wayland: protocol error (code %d)", code)
	}
	return fmt.Errorf("wayland: protocol error (code %d): %s", code, msg)
}

// dataControlManager returns the preferred available data-control manager
// interface name from the advertised globals, or ok=false if none is present.
func dataControlManager(globals map[string]wlGlobal) (string, wlGlobal, bool) {
	for _, iface := range dataControlManagers {
		if g, ok := globals[iface]; ok {
			return iface, g, true
		}
	}
	return "", wlGlobal{}, false
}

// Data-control protocol opcodes. ext_data_control_* and zwlr_data_control_*
// are structurally identical (ext was modeled on the wlroots protocol), so the
// same opcodes apply to whichever manager the compositor advertises.
const (
	// wl_registry
	regOpcodeBind = 0
	// wl_display
	dispOpcodeSync        = 0
	dispOpcodeGetRegistry = 1
	// manager requests
	mgrOpcodeCreateDataSource = 0
	mgrOpcodeGetDataDevice    = 1
	// device requests
	devOpcodeSetSelection = 0
	// set_primary_selection arrived in version 2 of zwlr_data_control_device_v1
	// and is present in ext_data_control_device_v1 from the start.
	devOpcodeSetPrimarySelection = 2
	// device events
	devEvtDataOffer = 0
	devEvtSelection = 1
	// finished means that the device is dead, in both protocols.
	devEvtFinished = 2
	// primary_selection is the selection event's sibling, differing only by
	// opcode — which is why the event loops must dispatch on the exact opcode
	// for the selection they were asked for, or they hand back the other
	// clipboard's data.
	devEvtPrimarySelection = 3
	// offer
	offerOpcodeReceive = 0
	offerOpcodeDestroy = 1
	offerEvtOffer      = 0
	// source requests
	srcOpcodeOffer = 0
	// source events
	srcEvtSend      = 0
	srcEvtCancelled = 1
)

// dataControlBind picks the version to bind a data-control manager at — the
// newest the compositor advertises, capped at the newest this package
// understands — and reports whether that version carries the primary
// selection.
//
// The two protocols differ here, and the difference matters: the wlroots one
// added the primary selection in version 2, whereas ext-data-control has had it
// since version 1, its only version so far. A single "version 2 or later" rule
// wrongly reports the primary selection missing under every compositor that
// offers ext — sway 1.12, KWin, GNOME 49 — because ext is the one preferred.
// Anything below the threshold can still serve the ordinary clipboard.
func dataControlBind(iface string, advertised uint32) (version uint32, primary bool) {
	newest, primarySince := uint32(2), uint32(2) // zwlr_data_control_manager_v1
	if iface == "ext_data_control_manager_v1" {
		newest, primarySince = 1, 1
	}
	version = min(advertised, newest)
	return version, version >= primarySince
}

// wlSelectionEvt is the device event announcing the current offer for sel.
func wlSelectionEvt(sel selection) uint16 {
	if sel == selPrimary {
		return devEvtPrimarySelection
	}
	return devEvtSelection
}

// wlSetSelectionOp is the device request that takes ownership of sel.
func wlSetSelectionOp(sel selection) uint16 {
	if sel == selPrimary {
		return devOpcodeSetPrimarySelection
	}
	return devOpcodeSetSelection
}

// MIME types we map each Format to, in order of preference when reading.
var (
	textMIMEs  = []string{"text/plain;charset=utf-8", "UTF8_STRING", "text/plain", "STRING", "TEXT"}
	imageMIMEs = []string{"image/png"}
	// text/uri-list is this format's portable encoding as well as the type
	// file managers exchange, so no conversion is needed on Wayland. GNOME's
	// Nautilus also publishes its own type alongside; only the standard one is
	// claimed here, since the others are not uri-list bodies.
	fileMIMEs = []string{"text/uri-list"}
)

// wlEncodeString encodes a Wayland string argument: a 32-bit length including
// the trailing NUL, the bytes, the NUL, and padding to a 32-bit boundary.
func wlEncodeString(s string) []byte {
	n := len(s) + 1
	padded := (n + 3) &^ 3
	out := make([]byte, 4+padded)
	binary.LittleEndian.PutUint32(out, uint32(n))
	copy(out[4:], s)
	return out
}

// bind issues wl_registry.bind for a global and returns the new object id.
func (w *wlConn) bind(registryID, name uint32, iface string, version uint32) (uint32, error) {
	id := w.newID()
	var num [4]byte
	p := make([]byte, 0, 12+len(iface))
	binary.LittleEndian.PutUint32(num[:], name)
	p = append(p, num[:]...)
	p = append(p, wlEncodeString(iface)...)
	binary.LittleEndian.PutUint32(num[:], version)
	p = append(p, num[:]...)
	binary.LittleEndian.PutUint32(num[:], id)
	p = append(p, num[:]...)
	return id, w.request(registryID, regOpcodeBind, p)
}

// sync issues wl_display.sync and returns the callback id; the callback's done
// event marks that the server has processed all prior requests.
func (w *wlConn) sync() (uint32, error) {
	id := w.newID()
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], id)
	return id, w.request(wlDisplayID, dispOpcodeSync, b[:])
}

// requestFd sends a request whose trailing fd argument is passed as ancillary
// data (SCM_RIGHTS); fd arguments occupy no space in the message body.
func (w *wlConn) requestFd(objID uint32, opcode uint16, payload []byte, fd int) error {
	size := 8 + len(payload)
	msg := make([]byte, size)
	binary.LittleEndian.PutUint32(msg[0:], objID)
	binary.LittleEndian.PutUint32(msg[4:], uint32(size)<<16|uint32(opcode))
	copy(msg[8:], payload)
	_, _, err := w.c.WriteMsgUnix(msg, syscall.UnixRights(fd), nil)
	return err
}

// wlRead reads the current clipboard selection for the given format.
func wlRead(ctx context.Context, sel selection, t Format) ([]byte, error) {
	// Wayland advertises selections by MIME type, so a format's MIME string is
	// offered and requested verbatim.
	mimes, ok := wlMIMEsFor(t)
	if !ok {
		return nil, errUnsupported
	}
	return wlReadSelection(ctx, sel, mimes)
}

// wlReadSelection connects to the compositor and reads the regular clipboard
// selection, returning the bytes for the first of mimes the current offer
// provides. It returns (nil, nil) if the clipboard is empty or holds none of
// the requested types.
func wlReadSelection(ctx context.Context, sel selection, mimes []string) ([]byte, error) {
	deadline := ioDeadline(ctx)
	w, _, deviceID, err := wlConnectDevice(ctx, deadline)
	if err != nil {
		return nil, err
	}
	defer w.Close()

	sync2, err := w.sync()
	if err != nil {
		return nil, err
	}

	if sel == selPrimary && !w.supportsPrimary() {
		return nil, errUnsupported
	}
	wantEvt := wlSelectionEvt(sel)

	// Collect the offers the device announces and the current selection.
	offers := make(map[uint32][]string)
	var current uint32
	for {
		obj, op, body, err := w.readEvent()
		if err != nil {
			return nil, err
		}
		switch {
		case obj == wlDisplayID && op == 0:
			return nil, wlDisplayError(body)
		case obj == deviceID && op == devEvtDataOffer && len(body) >= 4:
			offers[binary.LittleEndian.Uint32(body[0:])] = nil
		case obj == deviceID && op == wantEvt && len(body) >= 4:
			current = binary.LittleEndian.Uint32(body[0:])
		case op == offerEvtOffer:
			if _, isOffer := offers[obj]; isOffer {
				if mime, _, err := wlString(body, 0); err == nil {
					offers[obj] = append(offers[obj], mime)
				}
			}
		}
		if obj == sync2 && op == 0 {
			break
		}
	}
	if current == 0 {
		return nil, nil // empty clipboard
	}

	chosen := pickMIME(mimes, offers[current])
	if chosen == "" {
		return nil, nil // none of the requested formats are available
	}
	data, err := wlReceiveOffer(ctx, w, current, chosen, deadline)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		// A lost connection also closes the pipe, so check that it still works.
		w.limit.progress()
		sync3, err := w.sync()
		if err != nil {
			return nil, err
		}
		if _, _, err := (&wlWatcher{w: w, offers: offers}).next(sync3); err != nil {
			return nil, err
		}
		return nil, nil // normalize empty to nil, matching the X11 backend
	}
	return data, nil
}

// wlSelectionMIMEs returns the MIME types advertised by the current clipboard
// selection, or nil if the clipboard is empty. It mirrors wlReadSelection's
// offer-collection but returns the type list instead of receiving data.
func wlSelectionMIMEs(ctx context.Context, sel selection) ([]string, error) {
	w, _, deviceID, err := wlConnectDevice(ctx, ioDeadline(ctx))
	if err != nil {
		return nil, err
	}
	defer w.Close()

	if sel == selPrimary && !w.supportsPrimary() {
		return nil, errUnsupported
	}
	wantEvt := wlSelectionEvt(sel)

	sync2, err := w.sync()
	if err != nil {
		return nil, err
	}

	offers := make(map[uint32][]string)
	var current uint32
	for {
		obj, op, body, err := w.readEvent()
		if err != nil {
			return nil, err
		}
		switch {
		case obj == wlDisplayID && op == 0:
			return nil, wlDisplayError(body)
		case obj == deviceID && op == devEvtDataOffer && len(body) >= 4:
			offers[binary.LittleEndian.Uint32(body[0:])] = nil
		case obj == deviceID && op == wantEvt && len(body) >= 4:
			current = binary.LittleEndian.Uint32(body[0:])
		case op == offerEvtOffer:
			if _, isOffer := offers[obj]; isOffer {
				if mime, _, err := wlString(body, 0); err == nil {
					offers[obj] = append(offers[obj], mime)
				}
			}
		}
		if obj == sync2 && op == 0 {
			break
		}
	}
	if current == 0 {
		return nil, nil
	}
	return offers[current], nil
}

// wlEnumerateFormats maps the MIME types of the current selection to Format
// tokens, registering custom types on demand.
func wlEnumerateFormats(ctx context.Context, sel selection) []Format {
	mimes, err := wlSelectionMIMEs(ctx, sel)
	if err != nil {
		return nil
	}
	out := make([]Format, 0, len(mimes))
	for _, m := range mimes {
		out = append(out, wlFormatForMIME(m))
	}
	return out
}

// wlFormatForMIME maps a Wayland MIME type to a Format: any of the known text
// types to FmtText, image/png to FmtImage, text/uri-list to FmtFiles, and
// anything else to a custom format registered on demand.
//
// A MIME type a built-in already claims must be matched before the custom
// fallback, or the same clipboard data would be reachable under two tokens with
// different contracts — the built-in's, which may transcode, and a registered
// one, which promises the bytes verbatim. Enumeration is a separate path from
// wlMIMEsFor, so a new built-in has to be added in both.
func wlFormatForMIME(m string) Format {
	for _, builtin := range []struct {
		mimes  []string
		format Format
	}{
		{textMIMEs, FmtText},
		{imageMIMEs, FmtImage},
		{fileMIMEs, FmtFiles},
	} {
		for _, bm := range builtin.mimes {
			if m == bm {
				return builtin.format
			}
		}
	}
	return Register(m)
}

// wlReceiveOffer requests data for mime from the given offer and reads it from
// a pipe whose write end is handed to the compositor (SCM_RIGHTS).
// It gives up at deadline, after ioIdleTimeout without data or when ctx is done,
// as the owner may never close its end.
func wlReceiveOffer(ctx context.Context, w *wlConn, offerID uint32, mime string, deadline time.Time) ([]byte, error) {
	r, wp, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if err := w.requestFd(offerID, offerOpcodeReceive, wlEncodeString(mime), int(wp.Fd())); err != nil {
		wp.Close()
		return nil, err
	}
	wp.Close() // close our copy so the reader observes EOF once the source is done
	limit := newIOLimit(ctx, ioIdleTimeout, deadline)
	defer limit.stop()
	limit.attach(r.SetReadDeadline)
	return io.ReadAll(progressReader{r, limit})
}

// pickMIME returns the first of want that appears in have, or "".
func pickMIME(want, have []string) string {
	for _, m := range want {
		for _, a := range have {
			if a == m {
				return m
			}
		}
	}
	return ""
}

// wlConnectDevice opens a Wayland connection, discovers the globals, binds the
// data-control manager and the seat, and creates the data-control device. It
// returns the open connection (the caller must Close it), the manager id, and
// the device id. Server events from get_data_device are left unread for the
// caller to process.
func wlConnectDevice(ctx context.Context, deadline time.Time) (w *wlConn, managerID, deviceID uint32, err error) {
	w, err = wlConnect(ctx, ioIdleTimeout, deadline)
	if err != nil {
		return nil, 0, 0, err
	}

	registryID := w.newID()
	arg := make([]byte, 4)
	binary.LittleEndian.PutUint32(arg, registryID)
	if err = w.request(wlDisplayID, dispOpcodeGetRegistry, arg); err != nil {
		w.Close()
		return nil, 0, 0, err
	}
	sync1, err := w.sync()
	if err != nil {
		w.Close()
		return nil, 0, 0, err
	}

	globals := make(map[string]wlGlobal)
	for {
		obj, op, body, e := w.readEvent()
		if e != nil {
			w.Close()
			return nil, 0, 0, e
		}
		if obj == wlDisplayID && op == 0 {
			w.Close()
			return nil, 0, 0, wlDisplayError(body)
		}
		if obj == registryID && op == 0 && len(body) >= 4 {
			name := binary.LittleEndian.Uint32(body[0:])
			iface, off, e := wlString(body, 4)
			if e == nil && off+4 <= len(body) {
				globals[iface] = wlGlobal{name: name, version: binary.LittleEndian.Uint32(body[off:])}
			}
		}
		if obj == sync1 && op == 0 {
			break
		}
	}

	mgrIface, mgr, ok := dataControlManager(globals)
	if !ok {
		w.Close()
		return nil, 0, 0, errUnavailable
	}
	seat, ok := globals["wl_seat"]
	if !ok {
		w.Close()
		return nil, 0, 0, errUnavailable
	}
	// Bind the highest version the compositor advertises, capped at what this
	// package understands. Where that version lacks the primary selection,
	// supportsPrimary says so without failing the ordinary clipboard.
	bindVersion, primary := dataControlBind(mgrIface, mgr.version)
	if managerID, err = w.bind(registryID, mgr.name, mgrIface, bindVersion); err != nil {
		w.Close()
		return nil, 0, 0, err
	}
	seatID, err := w.bind(registryID, seat.name, "wl_seat", 1)
	if err != nil {
		w.Close()
		return nil, 0, 0, err
	}

	// manager.get_data_device(new_id device, seat)
	deviceID = w.newID()
	dd := make([]byte, 8)
	binary.LittleEndian.PutUint32(dd[0:], deviceID)
	binary.LittleEndian.PutUint32(dd[4:], seatID)
	if err = w.request(managerID, mgrOpcodeGetDataDevice, dd); err != nil {
		w.Close()
		return nil, 0, 0, err
	}
	w.primary = primary
	w.limit.progress()
	return w, managerID, deviceID, nil
}

// supportsPrimary reports whether the bound data-control interface is new enough
// for the primary selection.
func (w *wlConn) supportsPrimary() bool { return w.primary }

// wlWrite sets the clipboard selection to data for the given format and serves
// paste requests until ownership is lost: the selection is replaced (the
// source's cancelled event) or the connection ends. The returned channel
// matches the package Write contract.
func wlWrite(ctx context.Context, sel selection, t Format, data []byte) (<-chan struct{}, error) {
	return wlWriteAll(ctx, sel, []Item{{Format: t, Bytes: data}})
}

// wlMIMEsFor returns the MIME types a format is advertised under. The built-ins
// have several aliases each, all serving the same bytes.
func wlMIMEsFor(t Format) ([]string, bool) {
	switch t {
	case FmtText:
		return textMIMEs, true
	case FmtImage:
		return imageMIMEs, true
	case FmtFiles:
		return fileMIMEs, true
	default:
		mime, ok := formatMIME(t)
		if !ok {
			return nil, false
		}
		return []string{mime}, true
	}
}

// wlWriteAll offers every item's MIME types from a single data source and
// serves whichever one a requestor names (#151). One source carries the whole
// set, so the selection is replaced by all of them at once; a source per item
// would instead have each set_selection cancel the last.
func wlWriteAll(ctx context.Context, sel selection, items []Item) (<-chan struct{}, error) {
	mimes, data, err := wlOffers(items)
	if err != nil {
		return nil, err
	}
	w, managerID, deviceID, err := wlConnectDevice(ctx, ioDeadline(ctx))
	if err != nil {
		return nil, err
	}
	if sel == selPrimary && !w.supportsPrimary() {
		w.Close()
		return nil, errUnsupported
	}
	sourceID, err := w.setSelection(managerID, deviceID, sel, mimes)
	if err == nil {
		err = w.confirmSelection(sourceID)
	}
	if err != nil {
		w.Close()
		return nil, err
	}

	// The channel receives one signal when ownership is lost and closes when the
	// running pastes are finished, matching the package Write contract.
	done := make(chan struct{}, 1)
	go w.serveSelection(sourceID, data, pasteStallTimeout, done)
	return done, nil
}

// wlOffers returns the MIME types to advertise for items, in order, and the bytes to serve for each.
func wlOffers(items []Item) (mimes []string, data map[string][]byte, err error) {
	// data maps each advertised MIME type to the bytes to serve for it. The
	// first item claiming a type keeps it, matching the caller's ordering.
	data = make(map[string][]byte, len(items))
	for _, it := range items {
		ms, ok := wlMIMEsFor(it.Format)
		if !ok {
			return nil, nil, errUnsupported
		}
		for _, m := range ms {
			if _, dup := data[m]; dup {
				continue
			}
			data[m] = it.Bytes
			mimes = append(mimes, m)
		}
	}
	return mimes, data, nil
}

// setSelection requests a data source that offers mimes and makes it the selection.
func (w *wlConn) setSelection(managerID, deviceID uint32, sel selection, mimes []string) (sourceID uint32, err error) {
	// manager.create_data_source(new_id)
	sourceID = w.newID()
	arg := make([]byte, 4)
	binary.LittleEndian.PutUint32(arg, sourceID)
	if err := w.request(managerID, mgrOpcodeCreateDataSource, arg); err != nil {
		return 0, err
	}
	// source.offer(mime) for each advertised type
	for _, m := range mimes {
		if err := w.request(sourceID, srcOpcodeOffer, wlEncodeString(m)); err != nil {
			return 0, err
		}
	}
	// device.set_selection(source), or its primary-selection sibling
	return sourceID, w.request(deviceID, wlSetSelectionOp(sel), arg)
}

// confirmSelection waits until the requests of setSelection were processed, so
// callers can rely on the selection being set.
func (w *wlConn) confirmSelection(sourceID uint32) error {
	confirm, err := w.sync()
	if err != nil {
		return err
	}
	// Source events are left for serveSelection, as a slow requestor must not hold up Write.
	var early []byte
	for {
		obj, op, body, err := w.readEvent()
		if err != nil {
			return err
		}
		if obj == wlDisplayID && op == 0 {
			return wlDisplayError(body)
		}
		if obj == sourceID {
			early = binary.LittleEndian.AppendUint32(early, obj)
			early = binary.LittleEndian.AppendUint32(early, uint32(8+len(body))<<16|uint32(op))
			early = append(early, body...)
		}
		if obj == confirm && op == 0 {
			break
		}
	}
	// Ownership lasts until someone else copies, so ctx and deadline end here.
	if err := w.limit.clear(); err != nil {
		return err
	}
	w.rbuf = append(early, w.rbuf...)
	return nil
}

// serveSelection answers paste requests from data until ownership is lost, then closes w.
func (w *wlConn) serveSelection(sourceID uint32, data map[string][]byte, stall time.Duration, done chan<- struct{}) {
	defer close(done)
	var pastes sync.WaitGroup
	defer pastes.Wait()
	defer func() { done <- struct{}{} }()
	owned, release := context.WithCancel(context.Background())
	defer release()
	defer w.Close()
	for {
		obj, op, body, err := w.readEvent()
		if err != nil {
			return
		}
		switch {
		case obj == wlDisplayID && op == 0:
			return
		case obj == sourceID && op == srcEvtSend:
			// Taken here, as fds and events are paired in order.
			fd, ok := w.nextFd()
			if !ok {
				continue
			}
			mime, _, _ := wlString(body, 0)
			buf := data[mime]
			pastes.Go(func() { wlServeSend(owned, fd, buf, stall) })
		case obj == sourceID && op == srcEvtCancelled:
			return
		}
	}
}

// wlServeSend answers a data_source.send event by writing buf to the fd the
// requestor provided and closing it. An unoffered type has no buf and gets an
// empty reply. A paste may pause for as long as it likes until owned is done,
// and is dropped from then on if the reader does not take the next page (4 kB)
// within stall.
func wlServeSend(owned context.Context, fd int, buf []byte, stall time.Duration) {
	// Deadlines need this. Where they do not work, as on a regular file, the write has no limit.
	_ = syscall.SetNonblock(fd, true)
	f := os.NewFile(uintptr(fd), "wl-clipboard-send")
	defer f.Close()
	limit := func() { _ = f.SetWriteDeadline(time.Now().Add(stall)) }
	defer context.AfterFunc(owned, limit)()
	for len(buf) > 0 {
		// A page at a time, as one large Write does not show its progress.
		n, err := f.Write(buf[:min(len(buf), 4096)])
		if err != nil {
			return
		}
		buf = buf[n:]
		if owned.Err() != nil {
			limit()
		}
	}
}

// wlReconnectInterval is the wait before each attempt to replace a lost
// connection. It is a var only for tests.
var wlReconnectInterval = time.Second

// wlWatcher is one connection of wlWatch.
type wlWatcher struct {
	w        *wlConn
	deviceID uint32
	wantEvt  uint16
	format   Format
	mimes    []string
	offers   map[uint32][]string // MIME types of each announced offer
	unread   bool                // reading the content present at the start failed
}

// wlContent identifies content without keeping it, as it may be a password.
type wlContent struct {
	sum       [sha256.Size]byte
	sensitive bool
}

func wlContentOf(d Data) wlContent { return wlContent{sha256.Sum256(d.Bytes), d.Sensitive} }

// wlStartWatch connects and returns the watcher with the current content, which
// has no bytes if there is none in this format.
func wlStartWatch(ctx context.Context, sel selection, t Format, mimes []string) (_ *wlWatcher, _ Data, err error) {
	deadline := ioDeadline(ctx)
	w, _, deviceID, err := wlConnectDevice(ctx, deadline)
	if err != nil {
		return nil, Data{}, err
	}
	defer func() {
		if err != nil {
			w.Close()
		}
	}()
	if sel == selPrimary && !w.supportsPrimary() {
		return nil, Data{}, errUnsupported
	}
	s := &wlWatcher{w, deviceID, wlSelectionEvt(sel), t, mimes, make(map[uint32][]string), false}

	// Capture the current selection synchronously as the baseline (mirrors the
	// X11 watch reading the current value before returning), so a write that
	// happens right after Watch returns is reported rather than swallowed.
	var current uint32
	sync1, err := w.sync()
	if err != nil {
		return nil, Data{}, err
	}
	for {
		offerID, synced, err := s.next(sync1)
		if err != nil {
			return nil, Data{}, err
		}
		if synced {
			break
		}
		current = offerID
	}
	d, err := s.fetch(ctx, current, deadline)
	s.unread = err != nil
	// The wait for the next copy has no limit, so the deadline ends here.
	if err := w.limit.clear(); err != nil {
		return nil, Data{}, err
	}
	// Closing the connection when ctx is done unblocks readEvent.
	w.limit.stop = context.AfterFunc(ctx, func() { w.c.Close() })
	return s, d, nil
}

// next reads events until one announces a new selection, and returns its offer
// (0 if cleared), or until the callback is done.
func (s *wlWatcher) next(callback uint32) (offerID uint32, synced bool, err error) {
	for {
		obj, op, body, err := s.w.readEvent()
		if err != nil {
			return 0, false, err
		}
		switch {
		case obj == wlDisplayID && op == 0:
			return 0, false, wlDisplayError(body)
		case obj == callback && op == 0:
			return 0, true, nil
		case obj == s.deviceID && op == devEvtFinished:
			return 0, false, errUnavailable
		case obj == s.deviceID && op == devEvtDataOffer && len(body) >= 4:
			s.offers[binary.LittleEndian.Uint32(body[0:])] = nil
		case obj == s.deviceID && op == s.wantEvt && len(body) >= 4:
			return binary.LittleEndian.Uint32(body[0:]), false, nil
		case op == offerEvtOffer:
			if _, isOffer := s.offers[obj]; isOffer {
				if mime, _, err := wlString(body, 0); err == nil {
					s.offers[obj] = append(s.offers[obj], mime)
				}
			}
		}
	}
}

// fetch resolves the data for a selection event: it forgets stale offers,
// then reads the current selection's bytes (nil if empty or unsupported).
func (s *wlWatcher) fetch(ctx context.Context, offerID uint32, deadline time.Time) (Data, error) {
	for id := range s.offers {
		if id != offerID {
			s.w.request(id, offerOpcodeDestroy, nil)
			delete(s.offers, id)
		}
	}
	if offerID == 0 {
		return Data{}, nil
	}
	offered := s.offers[offerID]
	chosen := pickMIME(s.mimes, offered)
	if chosen == "" {
		return Data{}, nil
	}
	b, err := wlReceiveOffer(ctx, s.w, offerID, chosen, deadline)
	if err != nil || len(b) == 0 {
		return Data{}, err
	}
	return Data{Format: s.format, Bytes: b, Sensitive: containsAny(offered, x11SensitiveTarget)}, nil
}

// wlRestartWatch replaces a lost connection and reads the current content. It
// returns nil once ctx is done.
func wlRestartWatch(ctx context.Context, sel selection, t Format, mimes []string) (*wlWatcher, Data) {
	for {
		select {
		case <-ctx.Done():
			return nil, Data{}
		case <-time.After(wlReconnectInterval):
		}
		s, d, err := wlStartWatch(ctx, sel, t, mimes)
		if err != nil {
			continue
		}
		if !s.unread {
			return s, d
		}
		s.w.Close()
	}
}

// wlWatch watches the clipboard for changes of the given format and delivers
// each new value on the returned channel until ctx is cancelled (then the
// channel is closed). The data-control device reports a selection event on
// every change, so this is event-driven rather than polled.
// Only a failure of the first connection ends the watch. A later one is replaced
// when it is lost or a read on it fails, as a new one announces the content again.
func wlWatch(ctx context.Context, sel selection, t Format) <-chan Data {
	recv := make(chan Data, 1)
	mimes, ok := wlMIMEsFor(t)
	if !ok {
		close(recv)
		return recv
	}
	s, d, err := wlStartWatch(ctx, sel, t, mimes)
	if err != nil {
		close(recv)
		return recv
	}

	last := wlContentOf(d) // no bytes after the clipboard was cleared
	seen := last           // stays, as a dying compositor clears the clipboard first
	unread := s.unread
	go func() {
		defer close(recv)
		defer func() {
			if s != nil {
				s.w.Close()
			}
		}()
		for {
			offerID, _, err := s.next(0) // no event comes from object 0
			var d Data
			if err == nil {
				unread = false // from here on the content is new
				d, err = s.fetch(ctx, offerID, ioDeadline(ctx))
			}
			if err != nil {
				s.w.Close()
				if s, d = wlRestartWatch(ctx, sel, t, mimes); s == nil {
					return
				}
				if unread {
					seen, unread = wlContentOf(d), false
				}
				last = seen
				if d.Bytes == nil {
					continue // empty for now, the old content may still be restored
				}
			}
			content := wlContentOf(d)
			if content == last {
				continue
			}
			last = content
			if d.Bytes == nil {
				continue // cleared or unsupported format; nothing to deliver
			}
			seen = content
			select {
			case recv <- d:
			case <-ctx.Done():
				return
			}
		}
	}()
	return recv
}

// useWayland is set by initialize() when the native Wayland backend is in use,
// so read/write/watch dispatch to it instead of the X11 path.
var useWayland bool

// wlAvailable reports whether the process is in a Wayland session whose
// compositor exposes a data-control manager (ext or wlroots). It performs a
// real probe by connecting and listing globals.
func wlAvailable() bool {
	if os.Getenv("WAYLAND_DISPLAY") == "" {
		return false
	}
	globals, err := wlListGlobals()
	if err != nil {
		return false
	}
	_, _, ok := dataControlManager(globals)
	return ok
}
