# go-clipx

[![PkgGoDev](https://pkg.go.dev/badge/github.com/kaliv0/go-clipx)](https://pkg.go.dev/github.com/kaliv0/go-clipx)
[![GitHub Actions](https://github.com/kaliv0/go-clipx/actions/workflows/build.yml/badge.svg)](https://github.com/kaliv0/go-clipx/actions/workflows/build.yml)

`Clipx` is a clipboard library for text, images, files and any other MIME type, requiring no Cgo or external binaries.
<br>It is based on [golang-design/clipboard](https://github.com/golang-design/clipboard).

```go
import "github.com/kaliv0/go-clipx"
```

## Install

```bash
go get github.com/kaliv0/go-clipx
```

Runs on Linux (Wayland and X11) and macOS.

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

On Linux the program that writes also serves the data, so it is gone when the program exits, unless a clipboard manager kept a copy. `Write` returns a channel that receives one value when something else replaces the data, and is closed when the pastes still running then are finished. A program that exits after a write should wait for the close, or it can cut off a large paste:

```go
changed, err := clipx.Write(ctx, clipx.FmtText, []byte("text data"))
if err != nil {
	log.Fatal(err)
}
for range changed {
}
```

## Errors

```go
b, err := clipx.Read(ctx, clipx.FmtText)
switch {
case errors.Is(err, clipx.ErrNoData):      // nothing on the clipboard in this format
case errors.Is(err, clipx.ErrUnavailable): // no clipboard to reach, or no answer in time
case errors.Is(err, clipx.ErrUnsupported): // this platform cannot do that
}
```

Every call checks `ctx` before it starts. On Linux a running read or write also stops at the deadline of `ctx`, after 2 seconds without an answer or new data, or after 10 seconds in total. It then returns `ErrUnavailable`, never partial data. Canceling `ctx` during a call returns `context.Canceled`. `Formats` returns an empty list in these cases. Calls run one at a time, and these limits and `ctx` do not cover the wait for another call. On Linux `Watch` neither waits nor holds up other calls. On native Wayland, possibly also through XWayland, if the app that owns the clipboard exits or closes its end early, `Read` returns only the part it sent, or `ErrNoData` if it sent nothing.

`Init` has no `ctx`. On Linux it waits up to 10 seconds each for Wayland and X11 to answer, as they may still be starting. If one does not accept connections yet, `Init` does not wait for it.

The 2 and 10 seconds may change in a later version.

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

`Watch` reports changes until `ctx` is canceled. The channel closes once it has stopped, and a change that was not received by then may be dropped. Pass one or more formats, or none for text, images and files. Linux reports changes as they happen. macOS, and an X11 server without the XFIXES extension, are checked every 250 milliseconds. Content that is already there when `Watch` starts is not reported. On Linux the same content copied twice in a row is reported once.

```go
for data := range clipx.Watch(ctx, clipx.FmtText) {
	if data.Sensitive {
		continue // marked by a password manager
	}
	fmt.Println(string(data.Bytes))
}
```

- **When `Watch` cannot tell, `Sensitive` is true.** On X11 and macOS the check comes right after the read, and a copy that is replaced or gone by then is marked as sensitive. On X11 the check can also fail. It is retried twice, and then the copy is marked. On Wayland the answer comes with the copy itself.
- **An app that quits right after its copy** can lose the mark on X11, as another program may take over the content without it. Such a copy can arrive as not sensitive.
- **With `FromPrimary`** one selection with the mouse can be reported in several steps.
- **Apps that do not list their formats** count as not sensitive.
- **`Sensitive(ctx)`** answers the same question for the current content. It does not retry, so treat an error as sensitive: `if secret, err := clipx.Sensitive(ctx); err != nil || secret`.
- **A lost connection** to the X server or Wayland compositor does not end `Watch`. It connects again about once a second, and then reports content that differs from the last one. It does the same when an app does not hand over its copy. If the first connection to a Wayland compositor fails, the channel is closed at once.

## Options

`FromPrimary` works only on X11 and Wayland.

```go
// The primary selection: selected with the mouse, pasted with the middle button.
// Returns ErrUnsupported on macOS and on Wayland compositors without primary selection support.
sel, err := clipx.Read(ctx, clipx.FmtText, clipx.FromPrimary())
```

## Platforms

| Platform | Talks to | Needs at runtime |
|----------|----------|------------------|
| Linux | Wayland or X11 | a Wayland compositor with data-control, or an X server |
| macOS | the system pasteboard | nothing |

On Linux, Wayland is used when the compositor offers `ext-data-control-v1` or `wlr-data-control-unstable-v1`, and X11 (or XWayland) otherwise.

`Clipx` started from upstream v0.11.0 (`d95c794`). Removed since then: Windows, Android, iOS, the browser, the BSDs, the no-Cgo stub for other platforms, the `gclip-gui` demo, and the `Loops` option. The package does not compile on other platforms.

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

[`cmd/clipx`](cmd/clipx) copies and pastes from the shell:

```bash
go install github.com/kaliv0/go-clipx/cmd/clipx@latest
```

## Tests

`make test` runs the tests that need no display. The others overwrite the clipboard, so `make test-x11` and `make test-wayland` run them in a container.

## See also

- [ARCHITECTURE.md](ARCHITECTURE.md) explains how `clipx` works internally.
- For a full app built on `clipx`, see [Homie](https://github.com/kaliv0/homie), a terminal-based clipboard manager.
