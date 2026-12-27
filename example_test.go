// Copyright 2021 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

package clipx_test

import (
	"context"
	"fmt"
	"time"

	"github.com/kaliv0/go-clipx"
)

func ExampleWrite() {
	err := clipx.Init()
	if err != nil {
		panic(err)
	}

	if _, err := clipx.Write(context.Background(), clipx.FmtText, []byte("Hello, 世界")); err != nil {
		panic(err)
	}
	// Output:
}

func ExampleRead() {
	err := clipx.Init()
	if err != nil {
		panic(err)
	}

	b, err := clipx.Read(context.Background(), clipx.FmtText)
	if err != nil {
		panic(err)
	}
	fmt.Println(string(b))
	// Output:
	// Hello, 世界
}

func ExampleWatch() {
	err := clipx.Init()
	if err != nil {
		panic(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*2)
	defer cancel()

	changed := clipx.Watch(context.Background(), clipx.FmtText)
	go func(ctx context.Context) {
		clipx.Write(ctx, clipx.FmtText, []byte("你好，world"))
	}(ctx)
	fmt.Println(string((<-changed).Bytes))
	// Output:
	// 你好，world
}

// ExampleRegister shows the escape hatch for bytes that must not be
// transcoded. FmtImage is a PNG format, not a generic image format: it
// re-encodes whatever it is given. A registered MIME type is raw passthrough,
// so the exact bytes go on the clipboard and come back unchanged.
//
// Register needs no Init — it only allocates the token.
func ExampleRegister() {
	jpg := clipx.Register("image/jpeg")

	fmt.Println(clipx.FmtImage.MIME()) // re-encoded to this, always
	fmt.Println(jpg.MIME())            // exchanged verbatim
	// Output:
	// image/png
	// image/jpeg
}
