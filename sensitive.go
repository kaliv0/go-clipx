// Copyright 2026 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

package clipx

import (
	"context"
	"slices"
	"time"
)

// sensitiveTimeout limits each check Watch makes. It is a var only for tests.
var sensitiveTimeout = time.Second

// Sensitive reports whether the application that put the current content on
// the clipboard marked it as sensitive: not to be shown, kept or shared.
// Password managers mark the passwords they copy this way, and a clipboard
// manager, a history, or a tool that syncs the clipboard between machines
// should leave such content alone.
//
//	if secret, err := clipx.Sensitive(ctx); err != nil || secret {
//		return // do not keep or upload it
//	}
//
// The marker is a platform convention:
//
//   - macOS: the org.nspasteboard.ConcealedType or TransientType pasteboard
//     type (nspasteboard.org);
//   - X11 and Wayland: the x-kde-passwordManagerHint target, set by KeePassXC
//     and KDE.
//
// An app that does not list its formats counts as not sensitive. An error means
// the check itself failed, so the content may be sensitive.
//
// Values from Watch carry the same answer in Data.Sensitive, except that Watch
// marks a copy as sensitive when it cannot tell, see there. Pass FromPrimary to
// ask about the primary selection.
func Sensitive(ctx context.Context, opts ...Option) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	lock.Lock()
	defer lock.Unlock()
	return sensitive(ctx, newConfig(opts).sel)
}

// sensitiveOrUnknown is the check of the polling watchers. It retries a failure
// twice and then answers true, as the content could be a password.
func sensitiveOrUnknown(ctx context.Context, sel selection) bool {
	check := func() (bool, error) {
		lock.Lock()
		defer lock.Unlock()
		// Started under the lock, so that waiting for another call does not use it up.
		ctx, cancel := context.WithTimeout(ctx, sensitiveTimeout)
		defer cancel()
		return sensitive(ctx, sel)
	}
	for range 3 {
		if ctx.Err() != nil {
			break
		}
		if secret, err := check(); err == nil {
			return secret
		}
	}
	return true
}

// containsAny reports whether names holds any of markers.
func containsAny(names []string, markers ...string) bool {
	for _, m := range markers {
		if slices.Contains(names, m) {
			return true
		}
	}
	return false
}
