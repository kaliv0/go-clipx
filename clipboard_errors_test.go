// Copyright 2021 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

package clipx_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaliv0/go-clipx"
)

// TestReadReportsNoData is the wart this release fixes: a read of a format the
// clipboard does not hold used to return a bare nil, indistinguishable from a
// clipboard that could not be reached at all. There was an unexported debug flag
// in the package whose only job was printing the difference to stderr.
func TestReadReportsNoData(t *testing.T) {
	skipWithoutClipboard(t)

	// Put text on the clipboard, then ask for a format nothing has written.
	clipx.Write(context.Background(), clipx.FmtText, []byte("only text here"))
	absent := clipx.Register("application/x.golang-design.clipboard-absent")

	got, err := clipx.Read(context.Background(), absent)
	if got != nil {
		t.Fatalf("Read of an absent format = %q, want nil", got)
	}
	if !errors.Is(err, clipx.ErrNoData) {
		t.Fatalf("Read of an absent format returned %v, want ErrNoData", err)
	}
}

// TestReadHonorsCancelledContext checks the context is consulted before any work
// happens, so a caller that has already given up does not start clipboard I/O.
func TestReadHonorsCancelledContext(t *testing.T) {
	skipWithoutClipboard(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := clipx.Read(ctx, clipx.FmtText); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read with a cancelled context returned %v, want context.Canceled", err)
	}
	if _, err := clipx.Write(ctx, clipx.FmtText, []byte("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Write with a cancelled context returned %v, want context.Canceled", err)
	}
	if _, err := clipx.Formats(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Formats with a cancelled context returned %v, want context.Canceled", err)
	}
}

// TestErrorsAreDistinguishable checks the sentinels do not collapse into each
// other, which is the only reason to have more than one.
func TestErrorsAreDistinguishable(t *testing.T) {
	if errors.Is(clipx.ErrNoData, clipx.ErrUnavailable) ||
		errors.Is(clipx.ErrUnavailable, clipx.ErrNoData) {
		t.Fatal("ErrNoData and ErrUnavailable compare equal; a caller cannot tell an empty clipboard from an unreachable one")
	}
	if errors.Is(clipx.ErrUnsupported, clipx.ErrUnavailable) ||
		errors.Is(clipx.ErrUnavailable, clipx.ErrUnsupported) {
		t.Fatal("ErrUnsupported and ErrUnavailable compare equal")
	}
}
