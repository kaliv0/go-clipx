// Copyright 2026 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

package clipx_test

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/kaliv0/go-clipx"
)

// sensitiveMarker is the format a password manager adds on this platform to
// say that what it copied is secret.
func sensitiveMarker(t *testing.T) clipx.Format {
	t.Helper()
	if runtime.GOOS == "darwin" {
		return clipx.Register("org.nspasteboard.ConcealedType")
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		t.Skip("Wayland is covered cross-process (clipboard_sensitive_wayland_test.go)")
	}
	return clipx.Register("x-kde-passwordManagerHint")
}

// copySecret copies text the way a password manager does: with the marker.
func copySecret(t *testing.T, ctx context.Context, text string) {
	t.Helper()
	if _, err := clipx.WriteAll(ctx,
		clipx.Item{Format: clipx.FmtText, Bytes: []byte(text)},
		clipx.Item{Format: sensitiveMarker(t), Bytes: []byte("secret")},
	); err != nil {
		t.Fatalf("copying a secret: %v", err)
	}
}

// TestSensitive is #178: a password copied from a password manager carries
// a marker, and a tool that keeps or syncs the clipboard must be able to see
// it. Formats dropped every such marker, since none is MIME-shaped.
func TestSensitive(t *testing.T) {
	skipWithoutClipboard(t)
	ctx := context.Background()
	sensitiveMarker(t) // skips on Wayland

	copySecret(t, ctx, "hunter2")
	if secret, err := clipx.Sensitive(ctx); err != nil || !secret {
		t.Fatalf("after copying a marked password: Sensitive() = %v, %v; want true", secret, err)
	}

	if _, err := clipx.Write(ctx, clipx.FmtText, []byte("just text")); err != nil {
		t.Fatal(err)
	}
	if secret, err := clipx.Sensitive(ctx); err != nil || secret {
		t.Fatalf("after copying plain text: Sensitive() = %v, %v; want false", secret, err)
	}
}

// TestWatchReportsSensitive: Watch is how a syncing tool sees each copy, so
// each value it delivers says whether it was marked.
func TestWatchReportsSensitive(t *testing.T) {
	skipWithoutClipboard(t)
	sensitiveMarker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	ch := clipx.Watch(ctx, clipx.FmtText)
	time.Sleep(time.Second) // let the watcher take its baseline

	next := func(want string) clipx.Data {
		t.Helper()
		for {
			select {
			case d, ok := <-ch:
				if !ok {
					t.Fatalf("watch closed before %q arrived", want)
				}
				if string(d.Bytes) == want {
					return d
				}
			case <-ctx.Done():
				t.Fatalf("%q never arrived", want)
			}
		}
	}

	copySecret(t, ctx, "watched-secret")
	if d := next("watched-secret"); !d.Sensitive {
		t.Error("a marked password arrived with Sensitive false")
	}
	if _, err := clipx.Write(ctx, clipx.FmtText, []byte("watched-plain")); err != nil {
		t.Fatal(err)
	}
	if d := next("watched-plain"); d.Sensitive {
		t.Error("plain text arrived with Sensitive true")
	}
}
