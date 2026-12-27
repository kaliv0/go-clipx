# AGENTS.md: using go-clipx in other projects

This file is for agents integrating `go-clipx` into a caller app.

## Identity

| | |
|--|--|
| Module | `github.com/kaliv0/go-clipx` |
| Package import name | `clipx` |
| Docs | [README.md](README.md), [pkg.go.dev](https://pkg.go.dev/github.com/kaliv0/go-clipx) |
| Demo | [`cmd/gclip`](cmd/gclip) |

```go
import "github.com/kaliv0/go-clipx"
```

`go-clipx` is a next iteration of [golang-design/clipboard](https://github.com/golang-design/clipboard), stripped to Linux and macOS. It needs no Cgo.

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
- Options: `FromPrimary()` and `Loops(n)`, both for X11 and Wayland only.

## Rules

- Call `Init` once, before other calls, and handle its error. A Linux host without a display fails here.
- Treat `ErrNoData` as an empty clipboard, not as a failure. `ErrUnavailable` means no clipboard, `ErrUnsupported` means the platform cannot do it.
- On Linux the writing process serves the data. Keep it running for as long as the data should be pasteable.
- The channel from `Write` fires when the data is replaced. Do not wait on it to learn that the write finished.
- Each write replaces the whole clipboard. Use `WriteAll` for several formats of the same content.
- Skip content marked by `Sensitive` or `Data.Sensitive` when storing or syncing the clipboard.
- On native Wayland a read does not follow the deadline of `ctx` yet. Other calls wait while it runs.
- `Loops` is ignored on macOS, so it does not clear a secret there.

## Common mistakes

- Adding an import alias. The package name is already `clipx`.
- Expecting the package to compile on Windows, the BSDs or mobile.
- Running the tests on a desktop. They overwrite the clipboard, so use `make test-x11` and `make test-wayland`.
