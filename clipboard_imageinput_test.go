// Copyright 2021 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

package clipx_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg" // also registers the JPEG decoder used by Write's normalization
	"image/png"
	"testing"

	"github.com/kaliv0/go-clipx"
)

// testJPEG returns an 8x8 JPEG.
func testJPEG(t *testing.T) []byte {
	t.Helper()
	src := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := range 8 {
		for x := range 8 {
			src.Set(x, y, color.RGBA{R: uint8(x * 32), G: uint8(y * 32), B: 64, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, src, nil); err != nil {
		t.Fatalf("jpeg encode: %v", err)
	}
	return buf.Bytes()
}

// TestWriteImageAcceptsJPEG verifies Write(FmtImage, ...) accepts a non-PNG
// image (JPEG here) when its decoder is registered, normalizes it to PNG, and
// serves PNG back (#155). Without normalization the raw JPEG bytes would be
// stored under the image format and Read would return non-PNG data.
func TestWriteImageAcceptsJPEG(t *testing.T) {
	skipWithoutClipboard(t)

	clipx.Write(context.TODO(), clipx.FmtImage, testJPEG(t))

	got, _ := clipx.Read(context.TODO(), clipx.FmtImage)
	if got == nil {
		t.Fatal("Read(FmtImage) returned nil after writing a JPEG")
	}
	if !bytes.HasPrefix(got, []byte("\x89PNG\r\n\x1a\n")) {
		t.Fatalf("clipboard image is not PNG-encoded (Write should normalize JPEG to PNG)")
	}
	img, err := png.Decode(bytes.NewReader(got))
	if err != nil {
		t.Fatalf("decode clipboard PNG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 8 || b.Dy() != 8 {
		t.Fatalf("decoded image is %dx%d, want 8x8", b.Dx(), b.Dy())
	}
}
