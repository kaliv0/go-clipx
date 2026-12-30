// Copyright 2021 The golang.design Initiative Authors.
// All rights reserved. Use of this source code is governed
// by a MIT license that can be found in the LICENSE file.
//
// Written by Changkun Ou <changkun.de>

package main // go install github.com/kaliv0/go-clipx/cmd/clipx@latest

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/kaliv0/go-clipx"
)

func usage() {
	fmt.Fprintf(os.Stderr, `clipx is a command that provides clipboard interaction.

usage: clipx [-copy|-paste] [-f <file>]

options:
`)
	flag.PrintDefaults()
	fmt.Fprintf(os.Stderr, `
examples:
clipx -paste                    paste from clipboard and prints the content
clipx -paste -f x.txt           paste from clipboard and save as text to x.txt
clipx -paste -f x.png           paste from clipboard and save as image to x.png

cat x.txt | clipx -copy         copy content from x.txt to clipboard
clipx -copy -f x.txt            copy content from x.txt to clipboard
clipx -copy -f x.png            copy x.png as image data to clipboard
`)
	os.Exit(2)
}

var (
	in   = flag.Bool("copy", false, "copy data to clipboard")
	out  = flag.Bool("paste", false, "paste data from clipboard")
	file = flag.String("f", "", "source or destination to a given file path")
)

func main() {
	flag.Usage = usage
	flag.Parse()
	if !*in && !*out {
		usage()
	}
	err := clipx.Init()
	if err == nil {
		if *out {
			err = pst()
		} else {
			err = cpy()
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func cpy() error {
	var t clipx.Format
	ext := strings.ToLower(filepath.Ext(*file))

	switch ext {
	case ".png":
		t = clipx.FmtImage
	case ".txt":
		fallthrough
	default:
		t = clipx.FmtText
	}

	var (
		b   []byte
		err error
	)
	if *file != "" {
		b, err = os.ReadFile(*file)
		if err != nil {
			return err
		}
	} else {
		b, err = io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
	}

	// Wait until clipboard content has been changed and running pastes are finished.
	changed, err := clipx.Write(context.TODO(), t, b)
	if err != nil {
		return err
	}
	for range changed {
	}
	return nil
}

func pst() error {
	t, ext := clipx.FmtText, strings.ToLower(filepath.Ext(*file))
	if ext == ".png" {
		t = clipx.FmtImage
	}
	b, err := clipx.Read(context.TODO(), t)
	// Try the image only if there is no text, so that a failed text read is not hidden.
	if errors.Is(err, clipx.ErrNoData) && ext != ".png" && ext != ".txt" {
		b, err = clipx.Read(context.TODO(), clipx.FmtImage)
	}
	// An empty clipboard is an error only with -f, so that an old file is not taken for new content.
	if err != nil && (*file != "" || !errors.Is(err, clipx.ErrNoData)) {
		return err
	}

	if *file != "" {
		return os.WriteFile(*file, b, 0o644)
	}

	for len(b) > 0 {
		n, err := os.Stdout.Write(b)
		if err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}
