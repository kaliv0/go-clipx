# go-clipx

[![PkgGoDev](https://pkg.go.dev/badge/github.com/kaliv0/go-clipx)](https://pkg.go.dev/github.com/kaliv0/go-clipx)
[![GitHub Actions](https://github.com/kaliv0/go-clipx/actions/workflows/build.yml/badge.svg)](https://github.com/kaliv0/go-clipx/actions/workflows/build.yml)

`Clipx` is a next iteration of [golang-design/clipboard](https://github.com/golang-design/clipboard), based on v0.11.0 (`d95c794`). It is a Go library to copy and paste text, images, files and any MIME type on Linux and macOS, without Cgo.

```go
import "github.com/kaliv0/go-clipx"
```

## Install

```bash
go get github.com/kaliv0/go-clipx
```

| Platform | Talks to | Needs at runtime |
|----------|----------|------------------|
| Linux | Wayland or X11 | a Wayland compositor with data-control, or an X server |
| macOS | the system pasteboard | nothing |

On Linux, Wayland is used when the compositor offers `ext-data-control-v1` or `wlr-data-control-unstable-v1`, and X11 (or XWayland) otherwise.

Removed from upstream: Windows, Android, iOS, the browser, the BSDs, the no-Cgo stub for other platforms, and the `gclip-gui` demo. The package does not compile on other platforms.

## Quick start

Call `Init` once before anything else. It fails if there is no clipboard to talk to.

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/kaliv0/go-clipx"
)

func main() {
	if err := clipx.Init(); err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()

	if _, err := clipx.Write(ctx, clipx.FmtText, []byte("hello, world")); err != nil {
		log.Fatal(err)
	}

	b, err := clipx.Read(ctx, clipx.FmtText)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(string(b))
}
```

On Linux the program that writes also serves the data, so it is gone when the program exits, unless a clipboard manager kept a copy. `Write` returns a channel that fires once, when something else replaces the data:

```go
changed, err := clipx.Write(ctx, clipx.FmtText, []byte("text data"))
if err != nil {
	log.Fatal(err)
}
<-changed
```

## Errors

```go
b, err := clipx.Read(ctx, clipx.FmtText)
switch {
case errors.Is(err, clipx.ErrNoData):      // nothing on the clipboard in this format
case errors.Is(err, clipx.ErrUnavailable): // no clipboard to reach
case errors.Is(err, clipx.ErrUnsupported): // this platform cannot do that
}
```

Every call checks `ctx` before it starts. On X11 a read also stops at the deadline of `ctx`, or after 5 seconds. A read on native Wayland does not follow the deadline yet.

## Formats

| Format | Bytes |
|--------|-------|
| `FmtText` | UTF-8 text |
| `FmtImage` | PNG. `Write` converts other encodings if their decoder is imported, for example `_ "image/jpeg"` |
| `FmtFiles` | `text/uri-list`. `ReadFiles` and `WriteFiles` work with absolute paths instead |
| `Register(mime)` | any MIME type, bytes unchanged |

```go
html := clipx.Register("text/html")

// Several formats in one copy, most preferred first.
clipx.WriteAll(ctx,
	clipx.Item{Format: html, Bytes: []byte("<b>hi</b>")},
	clipx.Item{Format: clipx.FmtText, Bytes: []byte("hi")},
)

// What is on the clipboard now.
formats, err := clipx.Formats(ctx)
for _, f := range formats {
	fmt.Println(f.MIME())
}
```

```go
clipx.WriteFiles(ctx, []string{"/home/me/report.pdf"})
paths, err := clipx.ReadFiles(ctx)
```

## Watch

`Watch` reports changes until `ctx` is canceled. Pass one or more formats, or none for text, images and files. Native Wayland reports changes as they happen. X11 and macOS are checked once a second.

```go
for data := range clipx.Watch(ctx, clipx.FmtText) {
	if data.Sensitive {
		continue // marked by a password manager
	}
	fmt.Println(string(data.Bytes))
}
```

`Sensitive(ctx)` answers the same question for the current content.

## Options

Both work only on X11 and Wayland.

```go
// The primary selection: selected with the mouse, pasted with the middle button.
// Returns ErrUnsupported on macOS and on Wayland compositors without primary selection support.
sel, err := clipx.Read(ctx, clipx.FmtText, clipx.FromPrimary())

// Dropped after one paste. Ignored on macOS, so it does not clear a secret there.
clipx.Write(ctx, clipx.FmtText, password, clipx.Loops(1))
```

## Cheat sheet

| Function | Purpose |
|----------|---------|
| `Init` | finds a clipboard, call it first |
| `Read`, `Write` | one format |
| `ReadAs` | read and decode in one step |
| `ReadFiles`, `WriteFiles` | file paths |
| `WriteAll` | several formats in one copy |
| `Register`, `Format.MIME` | custom formats |
| `Formats` | lists what is on the clipboard |
| `Watch` | reports changes |
| `Sensitive` | tells if a password manager marked the content |

## Command line

[`cmd/gclip`](cmd/gclip) copies and pastes from the shell:

```bash
go install github.com/kaliv0/go-clipx/cmd/gclip@latest
```

## Tests

The tests overwrite the clipboard. `make test-x11` and `make test-wayland` run them in a container instead.

## See also

`clipx` is made for [Homie](https://github.com/kaliv0/homie), a terminal-based clipboard manager.
