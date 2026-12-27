// Copyright 2021 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

package clipx_test

import (
	"context"
	"testing"
	"time"

	"github.com/kaliv0/go-clipx"
)

// enumerateRoundTrip writes known formats and asserts Formats() reports them
// with the right MIME identity. Platform backends that implement enumeration
// wire this into a build-tagged TestFormatsEnumerate; the helper itself is
// platform-agnostic.
func enumerateRoundTrip(t *testing.T) {
	t.Helper()

	skipWithoutClipboard(t)

	// A built-in format is reported after it is written.
	clipx.Write(context.TODO(), clipx.FmtText, []byte("enumerate-text"))
	if fs := waitForFormat(clipx.FmtText); !containsFormat(fs, clipx.FmtText) {
		t.Fatalf("Formats() after writing FmtText = %v, want it to include FmtText", fs)
	}

	// A custom MIME type is discovered and reported, and the returned token
	// carries its MIME identity.
	html := clipx.Register("text/html")
	clipx.Write(context.TODO(), html, []byte("<b>enumerate</b>"))
	fs := waitForFormat(html)
	if !containsFormat(fs, html) {
		t.Fatalf("Formats() after writing text/html = %v, want it to include the html token", fs)
	}
	if html.MIME() != "text/html" {
		t.Fatalf("html token MIME() = %q, want text/html", html.MIME())
	}
}

func containsFormat(fs []clipx.Format, want clipx.Format) bool {
	for _, f := range fs {
		if f == want {
			return true
		}
	}
	return false
}

// waitForFormat polls Formats() until it includes want (or a timeout), absorbing
// any brief delay between a write taking effect and a fresh enumeration seeing
// it.
func waitForFormat(want clipx.Format) []clipx.Format {
	var fs []clipx.Format
	for i := 0; i < 50; i++ {
		if fs, _ = clipx.Formats(context.TODO()); containsFormat(fs, want) {
			return fs
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fs
}
