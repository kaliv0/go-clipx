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
	"sync"
	"time"
)

// How long a call may take on X11 and Wayland. Both values are provisional and
// not based on measurements. They are vars only for tests. The probes of Init
// have only the total, as it keeps their answer while a server may still start.
var (
	ioIdleTimeout  = 2 * time.Second  // without an answer or a piece of content
	ioTotalTimeout = 10 * time.Second // even if content keeps arriving
)

// pasteStallTimeout is how long a paste may make no progress before it is
// dropped: on X11 between two chunks of a large (INCR) transfer, on Wayland once
// the content is replaced. An X server that does not take the next piece within
// it ends the whole write. It is a var only for tests.
var pasteStallTimeout = 5 * time.Second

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

var helpmsg = `%w: Failed to connect to the X11 display, so the clipboard
package will not work properly. Make sure an X server is running and the
DISPLAY environment variable is set.

If the clipboard package runs in an environment without a frame buffer,
such as a cloud server, it may be necessary to install xvfb:

	apt install -y xvfb

and initialize a virtual frame buffer:

	Xvfb :99 -screen 0 1024x768x24 > /dev/null 2>&1 &
	export DISPLAY=:99.0

Then this package should be ready to use.
`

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
		return fmt.Errorf(helpmsg, errUnavailable)
	}
	return nil
}

// enumerateFormats reports the formats currently on the clipboard, via the
// Wayland data-control offer or the X11 TARGETS list.
func enumerateFormats(ctx context.Context, sel selection) []Format {
	if useWayland {
		return wlEnumerateFormats(ctx, sel)
	}
	return x11EnumerateFormats(ctx, sel)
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
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(watchInterval):
			}
			b, err := read(ctx, sel, t)
			if err != nil {
				continue // a failed read is nothing new to report
			}
			if unread {
				unread = false
				owner, err := x11Owner(ctx, sel)
				if ownerErr != nil || err != nil || owner == firstOwner {
					last = b
					continue
				}
			}
			if b == nil || bytes.Equal(last, b) {
				continue
			}
			last = b
			d := Data{Format: t, Bytes: b, Sensitive: sensitiveOrUnknown(ctx, sel)}
			if !d.Sensitive {
				// The answer may be about newer content, trust it only if b is still there.
				if again, _ := read(ctx, sel, t); !bytes.Equal(again, b) {
					d.Sensitive = true
					last = nil // the same text copied again gets its own answer
				}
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

// sensitiveTimeout limits each check Watch makes. It is a var only for tests.
var sensitiveTimeout = time.Second

// sensitiveOrUnknown is the check of the polling watcher. It retries a failure
// twice and then answers true, as the content could be a password.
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
	if useWayland {
		mimes, err := wlSelectionMIMEs(ctx, sel)
		if err != nil {
			return false, ioError(ctx, err)
		}
		return containsAny(mimes, x11SensitiveTarget), nil
	}
	secret, err := x11Sensitive(ctx, sel)
	return secret, ioError(ctx, err)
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
