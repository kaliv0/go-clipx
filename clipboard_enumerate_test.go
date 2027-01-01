// Copyright 2021 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

package clipx_test

import (
	"context"
	"slices"
	"testing"

	"github.com/kaliv0/go-clipx"
)

// TestFormatsEnumerate writes known formats and asserts Formats() reports them
// with the right MIME identity.
func TestFormatsEnumerate(t *testing.T) {
	skipWithoutClipboard(t)

	// A built-in format is reported after it is written.
	clipx.Write(context.TODO(), clipx.FmtText, []byte("enumerate-text"))
	if fs, _ := clipx.Formats(context.TODO()); !slices.Contains(fs, clipx.FmtText) {
		t.Fatalf("Formats() after writing FmtText = %v, want it to include FmtText", fs)
	}

	// A custom MIME type is discovered and reported, and the returned token
	// carries its MIME identity.
	html := clipx.Register("text/html")
	clipx.Write(context.TODO(), html, []byte("<b>enumerate</b>"))
	if fs, _ := clipx.Formats(context.TODO()); !slices.Contains(fs, html) {
		t.Fatalf("Formats() after writing text/html = %v, want it to include the html token", fs)
	}
	if html.MIME() != "text/html" {
		t.Fatalf("html token MIME() = %q, want text/html", html.MIME())
	}
}
