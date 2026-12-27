// Copyright 2021 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

package clipx_test

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kaliv0/go-clipx"
)

// filesReady skips when this platform cannot exercise a file-list round-trip.
func filesReady(t *testing.T) {
	t.Helper()

	skipWithoutClipboard(t)
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		t.Skip("Wayland file lists are covered by the cross-process interop test")
	}
}

// testPaths returns absolute paths exercising the characters that break naive
// path handling: a space, a non-ASCII name, and a nested directory.
func testPaths(t *testing.T) []string {
	t.Helper()
	dir := t.TempDir()
	return []string{
		filepath.Join(dir, "a file.txt"),
		filepath.Join(dir, "ünïcode.txt"),
		filepath.Join(dir, "nested", "deep.bin"),
	}
}

// TestWriteReadFiles is the point of #152: a file list copied by this package
// comes back as the same paths, through each platform's own native
// representation (NSFilenamesPboardType, text/uri-list).
func TestWriteReadFiles(t *testing.T) {
	filesReady(t)

	want := testPaths(t)
	if ch, _ := clipx.WriteFiles(context.TODO(), want); ch == nil {
		t.Fatal("WriteFiles reported failure")
	}

	if got, _ := clipx.ReadFiles(context.TODO()); !reflect.DeepEqual(got, want) {
		t.Fatalf("ReadFiles() = %q, want %q", got, want)
	}
}

// TestFilesFormatIsEnumerated checks the enumeration path, which is separate
// from the read path on every backend: a consumer discovers a file list is
// available through Formats, not by trying to read one.
func TestFilesFormatIsEnumerated(t *testing.T) {
	filesReady(t)

	clipx.WriteFiles(context.TODO(), testPaths(t))

	formats, err := clipx.Formats(context.TODO())
	if err != nil {
		t.Fatalf("Formats: %v", err)
	}
	for _, f := range formats {
		if f == clipx.FmtFiles {
			if got := f.MIME(); got != "text/uri-list" {
				t.Fatalf("FmtFiles.MIME() = %q, want %q", got, "text/uri-list")
			}
			return
		}
	}
	t.Fatalf("Formats() = %v, want it to include FmtFiles after WriteFiles", formats)
}

// TestReadFilesRawBytes checks the portable byte encoding the format is
// documented to carry: Read(FmtFiles) is a text/uri-list body, whatever the
// platform stores underneath.
func TestReadFilesRawBytes(t *testing.T) {
	filesReady(t)

	paths := testPaths(t)
	clipx.WriteFiles(context.TODO(), paths)

	buf, _ := clipx.Read(context.TODO(), clipx.FmtFiles)
	if buf == nil {
		t.Fatal("Read(FmtFiles) returned nil after WriteFiles")
	}
	got := string(buf)
	for _, p := range paths {
		// Every path must appear as a file URI, not as a bare path.
		if !containsFileURI(got, p) {
			t.Fatalf("Read(FmtFiles) = %q, want it to carry %q as a file: URI", got, p)
		}
	}
}

// TestWriteAllWithFiles checks a file list composes with another format in one
// clipboard transaction, which is the case macOS could not serve through the
// per-item file-URL type.
func TestWriteAllWithFiles(t *testing.T) {
	filesReady(t)

	paths := testPaths(t)
	label := []byte("three files")

	// WriteFiles is Write(FmtFiles, ...) over a uri-list body; take that body
	// back out so the same list can go through WriteAll beside another format.
	clipx.WriteFiles(context.TODO(), paths)
	uris, _ := clipx.Read(context.TODO(), clipx.FmtFiles)

	clipx.WriteAll(context.TODO(),
		clipx.Item{Format: clipx.FmtFiles, Bytes: uris},
		clipx.Item{Format: clipx.FmtText, Bytes: label},
	)

	if got, _ := clipx.ReadFiles(context.TODO()); !reflect.DeepEqual(got, paths) {
		t.Fatalf("ReadFiles() = %q, want %q", got, paths)
	}
	if got, _ := clipx.Read(context.TODO(), clipx.FmtText); string(got) != string(label) {
		t.Fatalf("Read(FmtText) = %q, want %q", got, label)
	}
}

// containsFileURI reports whether a uri-list body names path. It checks for the
// "file:" scheme explicitly, so a backend handing back bare paths under the
// FmtFiles format — which would break every other platform's consumer — fails
// rather than passing on a substring match.
func containsFileURI(uriList, path string) bool {
	for _, line := range strings.Split(uriList, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "file:") {
			continue
		}
		u, err := url.Parse(line)
		if err != nil {
			continue
		}
		if u.Path == path {
			return true
		}
	}
	return false
}
