// Copyright 2026 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

package clipx

import (
	"context"
	"slices"
)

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
	if err := acquire(ctx); err != nil {
		return false, err
	}
	defer release()
	return sensitive(ctx, newConfig(opts).sel)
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
