// Copyright 2021 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

//go:build linux && !android

package clipx

// Linux clipboard dispatch. Both backends are pure Go: the native Wayland
// backend (clipboard_wayland.go) when a data-control manager is present,
// otherwise the X11 backend (clipboard_x11.go). Neither needs Cgo, so the
// package builds and runs on Linux with CGO_ENABLED=0 and no C toolchain.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// The time limits on X11 and Wayland. They are fixed, treat them as constants.
var (
	// How long a call may take. Both values are not based on
	// measurements and may change. The probes of Init have only the total, as it keeps their
	// answer while a server may still start.
	ioIdleTimeout  = 2 * time.Second  // without an answer or a piece of content
	ioTotalTimeout = 10 * time.Second // even if content keeps arriving

	// pasteStallTimeout is how long a paste may make no progress before it is
	// dropped: on X11 between two chunks of a large (INCR) transfer, on Wayland once
	// the content is replaced. An X server that does not take the next piece within
	// it ends the whole write.
	pasteStallTimeout = 5 * time.Second

	// sensitiveTimeout limits each check Watch makes.
	sensitiveTimeout = time.Second

	// wlReconnectInterval is the wait before each attempt to replace a lost
	// connection.
	wlReconnectInterval = time.Second
)

// ioDeadline is when a call should give up at the latest: the caller's deadline
// when it has one and it is sooner, and ioTotalTimeout from now otherwise.
func ioDeadline(ctx context.Context) time.Time {
	ceiling := time.Now().Add(ioTotalTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(ceiling) {
		return d
	}
	return ceiling
}

// ioLimit lets the I/O of a call fail after a while without progress, at the
// total deadline, and as soon as ctx is done.
type ioLimit struct {
	idle  time.Duration
	total time.Time
	next  time.Time   // when to give up without further progress
	stop  func() bool // detaches the limit from ctx

	mu   sync.Mutex
	set  func(time.Time) error // sets the deadline of the connection or pipe
	over bool                  // ctx is done or the limit is cleared
}

func newIOLimit(ctx context.Context, idle time.Duration, total time.Time) *ioLimit {
	l := &ioLimit{idle: idle, total: total}
	l.progress()
	l.stop = context.AfterFunc(ctx, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.over = true
		if l.set != nil {
			l.set(time.Now())
		}
	})
	return l
}

// attach applies the limit to a connection or pipe, given its deadline setter.
func (l *ioLimit) attach(set func(time.Time) error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.set = set
	if l.over {
		set(time.Now())
	} else {
		set(l.next)
	}
}

// progress restarts the idle limit.
func (l *ioLimit) progress() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.over {
		return // must not undo a cancel
	}
	l.next = time.Now().Add(l.idle)
	if l.total.Before(l.next) {
		l.next = l.total
	}
	if l.set != nil {
		l.set(l.next)
	}
}

// clear removes the limit. It fails if ctx is already done, as its hook may still expire the I/O.
func (l *ioLimit) clear() error {
	if !l.stop() {
		return os.ErrDeadlineExceeded
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.over = true
	return l.set(time.Time{})
}

// progressReader restarts the idle limit with every piece it reads.
type progressReader struct {
	r     io.Reader
	limit *ioLimit
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.limit.progress()
	}
	return n, err
}

func initialize() error {
	// Prefer the native Wayland backend when running under a Wayland session
	// that exposes a data-control manager; this avoids the XWayland bridge and
	// works without an X server. Fall back to X11 otherwise (including Wayland
	// sessions whose compositor lacks data-control, via XWayland).
	if wlAvailable() {
		useWayland = true
		return nil
	}
	if err := x11Test(); err != nil {
		return fmt.Errorf("%w: cannot connect to the X11 display, check that an X server is running and DISPLAY is set", errUnavailable)
	}
	return nil
}

// offeredNames lists what the selection is offered as: the MIME types of the
// Wayland data-control offer, or the X11 targets.
func offeredNames(ctx context.Context, sel selection) ([]string, error) {
	if useWayland {
		return wlSelectionMIMEs(ctx, sel)
	}
	return x11Targets(ctx, sel)
}

// enumerateFormats maps the offered names to Format tokens, registering custom
// MIME types on demand. X11 meta-targets such as TARGETS, MULTIPLE and TIMESTAMP
// have no '/', so they are ignored.
func enumerateFormats(ctx context.Context, sel selection) ([]Format, error) {
	names, err := offeredNames(ctx, sel)
	if err != nil {
		return nil, ioError(ctx, err)
	}
	out := make([]Format, 0, len(names))
	for _, n := range names {
		if f, ok := builtinFormat(n); ok {
			out = append(out, f)
		} else if useWayland || strings.Contains(n, "/") {
			out = append(out, Register(n))
		}
	}
	return out, nil
}

// builtinFormat maps an offered name to the built-in format that claims it.
//
// A name a built-in already claims must be matched here before the custom
// branch, or the same clipboard data would be reachable under two tokens with
// different contracts — the built-in's, which may transcode, and a registered
// one, which promises the bytes verbatim. Enumeration is a separate path from
// x11TargetFor and wlMIMEsFor, so a new built-in has to be added in all three.
func builtinFormat(name string) (Format, bool) {
	switch {
	case slices.Contains(textMIMEs, name):
		return FmtText, true
	case slices.Contains(imageMIMEs, name):
		return FmtImage, true
	case slices.Contains(fileMIMEs, name):
		return FmtFiles, true
	}
	return 0, false
}

func read(ctx context.Context, sel selection, t Format) (buf []byte, err error) {
	if useWayland {
		buf, err := wlRead(ctx, sel, t)
		return buf, ioError(ctx, err)
	}
	target, ok := x11TargetFor(t)
	if !ok {
		return nil, errUnsupported
	}
	// On X11 a MIME type is used directly as the target atom.
	buf, err = x11Read(ctx, sel, target)
	return buf, ioError(ctx, err)
}

func writeAll(ctx context.Context, sel selection, items []Item) (<-chan struct{}, error) {
	if useWayland {
		changed, err := wlWriteAll(ctx, sel, items)
		return changed, ioError(ctx, err)
	}
	changed, err := x11WritePayloads(ctx, sel, items)
	return changed, ioError(ctx, err)
}

func watch(ctx context.Context, sel selection, t Format) <-chan Data {
	if useWayland {
		return wlWatch(ctx, sel, t)
	}
	recv := make(chan Data, 1)
	// Before the first read, so that a copy made during it is not missed.
	events := &x11Events{ctx: ctx, sel: sel}
	events.listen()
	// Without the package lock, so that an app that hangs does not block other calls.
	last, err := read(ctx, sel, t)
	// If the first read fails, only the owner can tell later whether the content is old.
	unread := err != nil
	var firstOwner uint32
	var ownerErr error
	if unread {
		firstOwner, ownerErr = x11Owner(ctx, sel)
	}
	go func() {
		defer close(recv)
		defer events.close()
		var retry time.Duration
		if unread {
			retry = wlReconnectInterval
		}
		for {
			changed := events.wait(retry)
			if ctx.Err() != nil {
				return
			}
			b, err := read(ctx, sel, t)
			retry = 0
			if err != nil {
				retry = wlReconnectInterval
			} else if b == nil && changed {
				retry = watchInterval // the new owner may not be ready yet
			}
			unread = unread && !changed // after an event the content is new
			if err == nil && unread {
				unread = false
				owner, err := x11Owner(ctx, sel)
				if ownerErr != nil || err != nil || owner == firstOwner {
					last = b
				}
			}
			if b == nil || bytes.Equal(last, b) {
				continue
			}
			last = b // even if the mark is not certain, as the same text can come back without it
			d := Data{Format: t, Bytes: b, Sensitive: sensitiveOrUnknown(ctx, sel)}
			if !d.Sensitive {
				// The answer may be about newer content, trust it only if b is still there.
				again, _ := read(ctx, sel, t)
				d.Sensitive = !bytes.Equal(again, b)
			}
			select {
			case recv <- d:
			case <-ctx.Done():
				return
			}
		}
	}()
	return recv
}

// sensitiveOrUnknown is the check of the X11 watcher. It retries a failure twice
// and then answers true, as the content could be a password.
func sensitiveOrUnknown(ctx context.Context, sel selection) bool {
	for i := 0; i < 3 && ctx.Err() == nil; i++ {
		checkCtx, cancel := context.WithTimeout(ctx, sensitiveTimeout)
		secret, err := sensitive(checkCtx, sel)
		cancel()
		if err == nil {
			return secret
		}
	}
	return true
}

// sensitive reports whether the content was marked sensitive (see Sensitive):
// by the Wayland offer's MIME types, or the X11 selection's targets.
func sensitive(ctx context.Context, sel selection) (bool, error) {
	names, err := offeredNames(ctx, sel)
	return containsAny(names, x11SensitiveTarget), ioError(ctx, err)
}

// ioError maps every error except errUnsupported to context.Canceled if ctx was
// canceled, and to errUnavailable otherwise, with the cause unless it is a timeout.
func ioError(ctx context.Context, err error) error {
	switch {
	case err == nil, errors.Is(err, errUnsupported):
		return err
	case errors.Is(ctx.Err(), context.Canceled):
		return ctx.Err()
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, errUnavailable):
		return errUnavailable
	}
	return fmt.Errorf("%w: %w", errUnavailable, err)
}
