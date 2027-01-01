// Copyright 2021 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

package clipx_test

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"image/png"
	"os"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/kaliv0/go-clipx"
)

// skipWithoutClipboard skips a test when there is no working clipboard to
// exercise. Init is the authority on that.
func skipWithoutClipboard(t *testing.T) {
	t.Helper()
	if err := clipx.Init(); err != nil {
		t.Skipf("clipboard unavailable: %v", err)
	}
}

func TestClipboardInit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Only Linux may return error at the moment.")
	}

	if err := clipx.Init(); err != nil && !errors.Is(err, clipx.ErrUnavailable) {
		t.Fatalf("expect ErrUnavailable, but got: %v", err)
	}
}

func TestClipboard(t *testing.T) {
	skipWithoutClipboard(t)

	t.Run("image", func(t *testing.T) {
		data, err := os.ReadFile("tests/testdata/clipboard.png")
		if err != nil {
			t.Fatalf("failed to read gold file: %v", err)
		}
		clipx.Write(context.TODO(), clipx.FmtImage, data)

		b, _ := clipx.Read(context.TODO(), clipx.FmtText)
		if b != nil {
			t.Fatalf("read clipboard that stores image data as text should fail, but got len: %d", len(b))
		}

		b, _ = clipx.Read(context.TODO(), clipx.FmtImage)
		if b == nil {
			t.Fatalf("read clipboard that stores image data as image should success, but got: nil")
		}

		img1, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("write image is not png encoded: %v", err)
		}
		img2, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatalf("read image is not png encoded: %v", err)
		}

		if img1.Bounds() != img2.Bounds() {
			t.Fatalf("read image has bounds %v, want %v", img2.Bounds(), img1.Bounds())
		}
		r := img2.Bounds()
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				want, got := color.RGBAModel.Convert(img1.At(x, y)), color.RGBAModel.Convert(img2.At(x, y))
				if got != want {
					t.Fatalf("pixel (%d,%d) = %+v, want %+v", x, y, got, want)
				}
			}
		}
	})

	t.Run("text", func(t *testing.T) {
		data := []byte("golang.design/x/clipboard")
		clipx.Write(context.TODO(), clipx.FmtText, data)

		b, _ := clipx.Read(context.TODO(), clipx.FmtImage)
		if b != nil {
			t.Fatalf("read clipboard that stores text data as image should fail, but got len: %d", len(b))
		}
		b, _ = clipx.Read(context.TODO(), clipx.FmtText)
		if b == nil {
			t.Fatal("read clipboard taht stores text data as text should success, but got: nil")
		}

		if !reflect.DeepEqual(data, b) {
			t.Fatalf("read data from clipbaord is inconsistent with previous written data, got: %d, want: %d", len(b), len(data))
		}
	})
}

// TestClipboardRepeatedReads checks that a write can be pasted any number of times.
func TestClipboardRepeatedReads(t *testing.T) {
	skipWithoutClipboard(t)

	want := []byte("stays put")
	clipx.Write(context.TODO(), clipx.FmtText, want)
	for i := range 3 {
		if got, _ := clipx.Read(context.TODO(), clipx.FmtText); !bytes.Equal(got, want) {
			t.Fatalf("read %d = %q, want %q", i, got, want)
		}
	}
}

func TestClipboardMultipleWrites(t *testing.T) {
	skipWithoutClipboard(t)

	data, err := os.ReadFile("tests/testdata/clipboard.png")
	if err != nil {
		t.Fatalf("failed to read gold file: %v", err)
	}
	chg, _ := clipx.Write(context.TODO(), clipx.FmtImage, data)

	data = []byte("golang.design/x/clipboard")
	clipx.Write(context.TODO(), clipx.FmtText, data)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*2)
	defer cancel()

	select {
	case <-ctx.Done():
		t.Fatalf("failed to receive clipboard change notification")
	case _, ok := <-chg:
		if !ok {
			t.Fatalf("change channel is closed before receiving the changed clipboard data")
		}
	}
	_, ok := <-chg
	if ok {
		t.Fatalf("changed channel should be closed after receiving the notification")
	}

	b, _ := clipx.Read(context.TODO(), clipx.FmtImage)
	if b != nil {
		t.Fatalf("read clipboard that should store text data as image should fail, but got: %d", len(b))
	}

	b, _ = clipx.Read(context.TODO(), clipx.FmtText)
	if b == nil {
		t.Fatalf("read clipboard that should store text data as text should success, got: nil")
	}

	if !reflect.DeepEqual(data, b) {
		t.Fatalf("read data from clipbaord is inconsistent with previous write, want %s, got: %s", string(data), string(b))
	}
}

func TestClipboardConcurrentRead(t *testing.T) {
	skipWithoutClipboard(t)

	// This test check that concurrent read/write to the clipboard does
	// not cause crashes on some specific platform, such as macOS.
	done := make(chan bool, 2)
	go func() {
		defer func() {
			done <- true
		}()
		clipx.Read(context.TODO(), clipx.FmtText)
	}()
	go func() {
		defer func() {
			done <- true
		}()
		clipx.Read(context.TODO(), clipx.FmtImage)
	}()
	<-done
	<-done
}

func TestClipboardWriteEmpty(t *testing.T) {
	skipWithoutClipboard(t)

	chg1, _ := clipx.Write(context.TODO(), clipx.FmtText, nil)
	if got, _ := clipx.Read(context.TODO(), clipx.FmtText); got != nil {
		t.Fatalf("write nil to clipboard should read nil, got: %v", string(got))
	}
	clipx.Write(context.TODO(), clipx.FmtText, []byte(""))
	<-chg1

	if got, _ := clipx.Read(context.TODO(), clipx.FmtText); string(got) != "" {
		t.Fatalf("write empty string to clipboard should read empty string, got: `%v`", string(got))
	}
}

// nextEvent waits for the next event of a watch.
func nextEvent(t *testing.T, ch <-chan clipx.Data) clipx.Data {
	t.Helper()
	select {
	case d, ok := <-ch:
		if !ok {
			t.Fatal("watch channel closed before reporting the change")
		}
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("watch never reported the change")
		return clipx.Data{}
	}
}

func TestClipboardWatch(t *testing.T) {
	skipWithoutClipboard(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// clear clipboard
	clipx.Write(context.TODO(), clipx.FmtText, []byte(""))
	changed := clipx.Watch(ctx, clipx.FmtText)

	want := []byte("golang.design/x/clipboard")
	clipx.Write(context.TODO(), clipx.FmtText, want)
	data := nextEvent(t, changed)
	if !bytes.Equal(data.Bytes, want) {
		t.Fatalf("received data from watch mismatch, want: %v, got %v", string(want), string(data.Bytes))
	}
	if data.Format != clipx.FmtText {
		t.Fatalf("received data from watch has wrong format, want: %v, got %v", clipx.FmtText, data.Format)
	}

	cancel()
	// After the context is cancelled, watch must close the channel (per the
	// Watch doc). A buffered value may still be pending, so drain until the
	// channel is observed closed rather than asserting on a single receive.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-changed:
			if !ok {
				return // channel closed as documented
			}
			// A value was buffered before the close; keep draining.
		case <-deadline:
			t.Fatalf("changed channel was not closed after ctx cancellation")
		}
	}
}

// TestClipboardWatchMultiFormat exercises the variadic Watch: a single call
// observes more than one format at once and each received value is tagged with
// the format it was detected in. Watching with no format argument observes all
// supported formats. This test cannot compile against the old single-format
// Watch(ctx, Format) <-chan []byte signature.
func TestClipboardWatchMultiFormat(t *testing.T) {
	skipWithoutClipboard(t)

	img, err := os.ReadFile("tests/testdata/clipboard.png")
	if err != nil {
		t.Fatalf("failed to read test image: %v", err)
	}
	// Use a payload distinct from other tests and clear the clipboard first:
	// the Linux watcher emits only when the bytes differ from what it read at
	// startup, so a leftover identical string would suppress the text event.
	wantText := []byte("golang.design/x/clipboard#89-watch-multiformat")
	clipx.Write(context.TODO(), clipx.FmtText, []byte(""))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Watch all supported formats through a single call.
	changed := clipx.Watch(ctx)

	// The clipboard holds only the most recently written format, so wait for
	// each event before the next write.
	clipx.Write(context.TODO(), clipx.FmtText, wantText)
	if data := nextEvent(t, changed); data.Format != clipx.FmtText || !bytes.Equal(data.Bytes, wantText) {
		t.Fatalf("text event = (%v, %q), want (%v, %q)", data.Format, data.Bytes, clipx.FmtText, wantText)
	}

	clipx.Write(context.TODO(), clipx.FmtImage, img)
	data := nextEvent(t, changed)
	if data.Format != clipx.FmtImage {
		t.Fatalf("image event has format %v, want %v", data.Format, clipx.FmtImage)
	}
	// Image bytes round-trip through platform conversions
	// (TIFF), so assert the payload is a decodable PNG
	// rather than byte-identical to the source.
	if _, err := png.Decode(bytes.NewReader(data.Bytes)); err != nil {
		t.Fatalf("image event payload is not a valid PNG: %v", err)
	}
}

func BenchmarkClipboard(b *testing.B) {
	b.Run("text", func(b *testing.B) {
		data := []byte("golang.design/x/clipboard")

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			clipx.Write(context.TODO(), clipx.FmtText, data)
			_, _ = clipx.Read(context.TODO(), clipx.FmtText)
		}
	})
}
