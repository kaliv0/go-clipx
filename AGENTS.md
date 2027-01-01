# AGENTS.md: using go-clipx in other projects

This file is for agents integrating `go-clipx` into a caller app.

## Identity

| | |
|--|--|
| Module | `github.com/kaliv0/go-clipx` |
| Package import name | `clipx` |
| Architecture | [ARCHITECTURE.md](ARCHITECTURE.md): main flows, files, design rules, limits |
| Docs | [README.md](README.md), [pkg.go.dev](https://pkg.go.dev/github.com/kaliv0/go-clipx) |
| Demo | [`cmd/clipx`](cmd/clipx) |

```go
import "github.com/kaliv0/go-clipx"
```

`go-clipx` is a clipboard library for text, images, files and any other MIME type on Linux and macOS, requiring no Cgo or external binaries. It is based on [golang-design/clipboard](https://github.com/golang-design/clipboard).

## Core API

```go
Init() error
Read(ctx context.Context, t Format, opts ...Option) ([]byte, error)
Write(ctx context.Context, t Format, buf []byte, opts ...Option) (<-chan struct{}, error)
WriteAll(ctx context.Context, opts ...Option) (<-chan struct{}, error) // pass Items
Watch(ctx context.Context, opts ...Option) <-chan Data                 // pass Formats
Formats(ctx context.Context, opts ...Option) ([]Format, error)
Sensitive(ctx context.Context, opts ...Option) (bool, error)
ReadFiles(ctx context.Context, opts ...Option) ([]string, error)
WriteFiles(ctx context.Context, paths []string, opts ...Option) (<-chan struct{}, error)
ReadAs[T any](ctx context.Context, f Format, decode func([]byte) (T, error), opts ...Option) (T, error)
Register(mime string) Format
```

- Formats: `FmtText` (UTF-8), `FmtImage` (PNG), `FmtFiles` (`text/uri-list`), or a token from `Register`.
- Options: `FromPrimary()`, for X11 and Wayland only.

## Rules

- Call `Init` once, before other calls, and handle its error. A Linux host without a display fails here. It keeps its first answer, so it gives a display server that is still starting more time than other calls: up to 10 seconds each for Wayland and X11. It does not wait for one that does not accept connections yet.
- Treat `ErrNoData` as an empty clipboard, not as a failure. `ErrUnavailable` means no clipboard or no answer in time, `ErrUnsupported` means the platform cannot do it.
- On Linux the writing process serves the data. Keep it running for as long as the data should be pasteable.
- Do not change the bytes after passing them to `Write` or `WriteAll`. On Linux pastes may be served from them.
- The channel from `Write` receives a value when the data is replaced, and is closed when running pastes are finished. Before exiting, wait for the close with `for range changed {}`. Do not wait on it to learn that the write finished.
- Each write replaces the whole clipboard. Use `WriteAll` for several formats of the same content.
- Skip content marked by `Sensitive` or `Data.Sensitive` when storing or syncing the clipboard. `Watch` sets `Data.Sensitive` to true when it cannot tell: the check failed three times (X11), or the copy was replaced or gone before the check was done (X11, macOS). On X11 a marked copy can arrive as not sensitive if its app quits right after copying. `Sensitive` returns the error instead, so treat an error as sensitive. Apps that do not list their formats count as not sensitive.
- `Watch` does not report content that is there when it starts. Linux reports changes as they happen, and the same content copied twice in a row once. macOS, and an X11 server without the XFIXES extension, are checked every 250 ms. After a lost connection or a failed read, `Watch` tries again about once a second. After `ctx` is done the channel closes once `Watch` has stopped, and a change not received by then may be dropped. It closes at once if the first connection to a Wayland compositor fails. With `FromPrimary` one mouse selection can be reported in several steps.
- On Linux a read or write stops with `ErrUnavailable` at the deadline of `ctx`, after 2 seconds without an answer or new data, or after 10 seconds in total. Both limits may change in a later version. Canceling `ctx` during a call returns `context.Canceled`. `Formats` and `Sensitive` follow the same rules. Calls wait for each other. That wait ends with `ctx` in the same way, but the two limits do not cover it. On Linux `Watch` neither waits nor holds up other calls.
- On native Wayland, possibly also through XWayland, if the app that owns the clipboard exits or closes its end early, `Read` returns only the part it sent, or `ErrNoData` if it sent nothing.

## Common mistakes

- Adding an import alias. The package name is already `clipx`.
- Expecting the package to compile on Windows, the BSDs or mobile.
- Running the tests on a desktop. They overwrite the clipboard, so use `make test-x11` and `make test-wayland`.
