# go-clipx architecture

How `clipx` works inside: its main flows, files, backends, and the rules that changes must respect.
To use the library, see [README.md](README.md) and [AGENTS.md](AGENTS.md). The public API is described on [pkg.go.dev](https://pkg.go.dev/github.com/kaliv0/go-clipx).

## Contents

1. [Overview](#1-overview)
2. [Main flows](#2-main-flows)
3. [Files](#3-files)
4. [Shared layer](#4-shared-layer)
5. [X11 backend](#5-x11-backend)
6. [Wayland backend](#6-wayland-backend)
7. [macOS backend](#7-macos-backend)
8. [Watch](#8-watch)
9. [Tests](#9-tests)
10. [Design rules](#10-design-rules)
11. [Limits and timeouts](#11-limits-and-timeouts)
12. [Known limitations and caveats](#12-known-limitations-and-caveats)

## 1. Overview

`clipx` is one Go package with a small shared layer and three backends. Each backend talks to the system directly, without Cgo and without helper programs such as `xclip`.

```mermaid
flowchart TB
    app["Your program"] --> api["Shared layer<br/>public API, formats, lock"]
    api --> linux["Linux dispatch<br/>chosen once by Init"]
    api --> mac["macOS backend"]
    linux --> wl["Wayland backend"]
    linux --> x11["X11 backend"]
    wl <-->|"Unix socket"| comp["Compositor"]
    x11 <-->|"Unix socket or TCP"| server["X server or XWayland"]
    mac <-->|"Objective-C calls"| pb["NSPasteboard"]
```

**On Linux the program that copies also serves the data.** X11 and Wayland do not store copied content. Other apps ask the program that owns the clipboard for it when they paste. So `Write` starts a goroutine that answers them until something else is copied. On macOS the system stores the data.

The public API is the same everywhere. What a platform cannot do returns `ErrUnsupported`.

## 2. Main flows

### Init

`Init` runs once and keeps its result, also a failure.

- **Linux:** if `WAYLAND_DISPLAY` is set and the compositor offers a data-control protocol, the Wayland backend is used. Otherwise `Init` tries X11, which under Wayland means XWayland. The choice stays for the life of the process.
- **macOS:** there is nothing to choose, so `Init` always succeeds.

### Read

1. `Read` takes the package lock and calls `read` of the backend.
2. On Linux the backend opens a new connection, asks the owner of the clipboard for the format, collects the answer and closes the connection.
3. No content becomes `ErrNoData`. A read that was cut short by a time limit returns an error, never partial data.

`ReadFiles` and `ReadAs` are `Read` with a decoder on top. `Formats` and `Sensitive` ask only for the list of formats, not for the content.

### Write

```mermaid
sequenceDiagram
    participant P as Your program
    participant C as clipx
    participant S as X server or compositor
    participant A as Another app
    P->>C: Write
    C->>S: take ownership
    S-->>C: confirmed
    C-->>P: channel
    loop every paste
        A->>S: paste
        S->>C: request
        C-->>A: content
    end
    A->>S: copies something else
    S->>C: ownership lost
    C-->>P: one value on the channel
    Note over C: running pastes finish
    C-->>P: channel closed
```

1. `Write` is `WriteAll` with one item. `WriteAll` drops repeated formats and converts images to PNG.
2. The backend takes ownership and waits for the confirmation, so the data can be pasted as soon as `Write` returns.
3. From then on `ctx` and the time limits of the call no longer apply. The goroutine keeps its connection until the data is replaced.

On macOS the data goes to the pasteboard in one step. A goroutine checks once a second if it was replaced.

### Watch

```mermaid
flowchart LR
    change["Clipboard changes"] --> read["Read the content"]
    read --> same{"Same as<br/>the last one?"}
    same -->|yes| skip["Skip"]
    same -->|no| mark["Check the<br/>password mark"]
    mark --> deliver["Deliver Data"]
```

This is the flow on X11. [Section 8](#8-watch) describes it and how the other platforms differ.

## 3. Files

| File | Does |
|---|---|
| `clipboard.go` | Public API: `Init`, `Read`, `Write`, `WriteAll`, `Watch`, options, errors, the package lock |
| `format.go` | `Register`, `Formats`, `ReadAs`, and the registry of custom formats |
| `files.go` | Converts between file paths and `text/uri-list` |
| `sensitive.go` | `Sensitive` |
| `clipboard_linux.go` | Chooses between Wayland and X11, time limits, format names, X11 `watch` |
| `clipboard_x11.go` | X11 backend |
| `clipboard_wayland.go` | Wayland backend, including its `wlWatch` |
| `clipboard_darwin.go` | macOS backend |
| `cmd/clipx` | Command-line tool and demo |
| `hack/` | Scripts that run the tests in containers |

Each platform provides the same functions to the shared layer: `initialize`, `read`, `writeAll`, `watch`, `enumerateFormats` and `sensitive`.

Three modules are used: [purego](https://github.com/ebitengine/purego) calls Objective-C without Cgo, `golang.design/x/x11` encodes and decodes the X11 protocol, and `golang.org/x/image` decodes TIFF images on macOS. The Wayland protocol is implemented here.

Where new code goes:

- **Something all platforms share:** the shared files, never a copy in each backend.
- **Something X11 and Wayland share:** `clipboard_linux.go`.
- **A new built-in format:** `format.go` and `clipboard.go`, then its names in every backend. On Linux that is `builtinFormat`, `x11TargetFor` and `wlMIMEsFor`.

## 4. Shared layer

### The package lock

`Read`, `WriteAll`, `Formats` and `Sensitive` take one lock, so these calls run one at a time. Concurrent reads can crash on macOS. Waiting for the lock ignores `ctx`.

`Watch` takes the lock only on macOS, for each read. On Linux it uses its own connections, so an app that hangs does not hold up a `Write`.

### Formats

A `Format` is a number. The built-in ones are `FmtText`, `FmtImage` and `FmtFiles`. `Register` gives every other MIME type the next free number and always returns the same one for the same type.

| | Built-in formats | Registered formats |
|---|---|---|
| Content | converted where needed: images to PNG, file lists to `text/uri-list` | bytes unchanged |
| Name on X11 and Wayland | a fixed name or list of names | the MIME type |
| Name on macOS | the system's own type | the system's type if one is known, otherwise the MIME type |

`Formats` turns the names that an app offers back into `Format` values, and registers names it does not know.

### Options

`Format`, `Item` and `FromPrimary` all implement `Option`, so one argument list holds what a call works on and how. `newConfig` collects them.

### Errors

| Error | Meaning |
|---|---|
| `ErrNoData` | The clipboard was reached, but holds nothing in this format |
| `ErrUnavailable` | It could not be reached, or did not answer in time |
| `ErrUnsupported` | The platform cannot do this |

If `ctx` was canceled, the call returns `context.Canceled` instead. `Formats` has no way to report the first two and returns an empty list.

## 5. X11 backend

### Connections

Every call opens its own connection with an invisible window, and closes it at the end. A late answer to one call can therefore not be mistaken for the answer to another. For the same reason the window numbers start at a random value.

`roundTrip` sends a request and waits for its reply. `confirm` does the same for requests that have no reply. Events that arrive in between are kept for `nextEvent`.

### Reading

1. Ask who owns the selection. If nobody does, there is nothing to read, and no answer would ever come.
2. Ask the owner to store the content in a property of our window (`ConvertSelection`).
3. Read the property. Large content comes in chunks (the INCR protocol), which `readIncr` joins. If less arrives than announced, the read fails.

### Writing

`x11WriteAll` takes the selection and checks that it got it. `serveSelection` then answers requests:

- `TARGETS` gets the list of formats, in the order the caller gave.
- A format that was written gets its content. What does not fit into one request goes out in chunks. Several such transfers can run at the same time.
- Anything else is refused.

When another app takes the selection, no new requests are accepted, and running transfers are finished first.

## 6. Wayland backend

The compositor must offer `ext-data-control-v1` or `wlr-data-control-unstable-v1`. They let a program without a window use the clipboard. The two have the same messages, so one implementation serves both, and the first is preferred.

### Connections

Every call opens its own connection, lists what the compositor offers and creates a data-control device. A `sync` request marks the point where everything sent before has been processed.

### Reading

The compositor announces the current offer and its MIME types. `pickMIME` takes the first name that fits, for text for example `text/plain;charset=utf-8` before `UTF8_STRING`. The content comes through a pipe straight from the owner. The end of the pipe is the end of the content, as Wayland announces no size.

### Writing

One data source offers all formats, so they replace the clipboard together. `serveSelection` handles each paste in its own goroutine, so a slow app does not hold up the others.

A paste may pause for as long as it likes while the content is on the clipboard, because `wl-paste | less` does that too. After the content was replaced, a paste that makes no progress is dropped.

## 7. macOS backend

The backend calls AppKit through purego and uses the general pasteboard.

- **Every operation runs in its own autorelease pool** on a fixed OS thread. Without it, objects would leak or be released on the wrong thread.
- **Changes are found by polling** the change count of the pasteboard, as macOS has no event for it.
- **Images** are often stored as TIFF, for example screenshots. They are converted to PNG.
- **Common MIME types** are mapped to the system's types, for example `text/html` to `public.html`, so that other apps understand them.
- **Files** use `NSFilenamesPboardType`, which holds the whole list. The newer type holds one file per entry.
- There is no primary selection. Reads and writes return `ErrUnsupported`, and the channel of `Watch` is closed at once.

## 8. Watch

### Structure

`Watch` starts one watcher per format, each with its own connections. One goroutine per format forwards to the public channel. A copy that offers several watched formats is reported once for each.

Each watcher notes the current content before `Watch` returns. So a copy made right after the call is reported, and old content is not.

### How each platform notices a change

| | X11 | Wayland | macOS |
|---|---|---|---|
| Signal | XFIXES owner event on a connection that only listens | selection event | change count, every 250 ms |
| Without it | reads the content every 250 ms | not possible | not possible |
| Same content again | skipped, compares the bytes | skipped, compares a hash and the mark | reported |
| Lost connection | reconnects about once a second | reconnects about once a second | does not apply |

After a reconnect the current content is compared with the last one, so a copy made in the meantime is still reported.

### Passwords

Password managers add a marker to their copy: `x-kde-passwordManagerHint` on Linux, `org.nspasteboard.ConcealedType` or `TransientType` on macOS.

On Wayland the marker is part of the offer, so content and answer always belong together. On X11 and macOS it is a second question, and the clipboard can change in between:

- **X11:** read, check, and read again if the check said "not marked". If the content differs, the copy counts as sensitive. A failed check is tried three times in total and then counts as sensitive.
- **macOS:** if the change count moved during the check, the copy counts as sensitive.

On X11 only the content is compared, not the marker. When an app quits, GNOME can take over its content without the marker, and the password would otherwise arrive again as normal text.

### Stopping

When `ctx` ends, the connections are closed, which also ends a read that is waiting. The public channel closes only after all watchers have stopped. A change that nobody has received by then may be dropped.

## 9. Tests

| Kind | Needs | Run with |
|---|---|---|
| Time limits, lost connections, apps that hang | nothing, they use a fake X server (`fake_x11_test.go`) and a fake compositor (`fake_wayland_test.go`) | `make test`, `make test-race` |
| Real X server with `xclip` | Docker or Podman | `make test-x11` |
| Real compositor (headless sway) with `wl-clipboard` | Docker or Podman | `make test-wayland` |
| macOS | a Mac, or CI | `go test .` |

Tests with a real display overwrite the clipboard, so do not run them on a desktop.

`SWAY_SUITE=sid hack/test-wayland.sh` uses a newer sway, which offers `ext-data-control-v1`.

## 10. Design rules

Check these before changing the code they concern.

**API**

- The public API is stable. Functions are not removed and do not change their meaning.
- A failed or incomplete read is an error, except where the system gives no sign of it (see [section 12](#12-known-limitations-and-caveats)).
- No silent replacement: a call for the primary selection never uses the normal clipboard instead.
- Registered formats are never converted.

**Connections and goroutines**

- No call waits forever for another program. Every wait has a time limit or ends with `ctx`, except waiting for the package lock.
- X11 and Wayland `Watch` never take the package lock.
- On X11, listening and reading use separate connections.
- `Watch` closes its channel only after its goroutines have ended.
- The channel from `Write` closes only after running pastes are finished.

**Privacy**

- If `Watch` cannot tell whether a copy is a password, it counts as sensitive.
- Clipboard content never appears in errors.

**Time limits**

- The limits are variables in `clipboard_linux.go` and `clipboard.go`, but they are treated as constants.
- When one changes, also update the table below, [README.md](README.md), [AGENTS.md](AGENTS.md) and the comments in `clipboard.go`.

## 11. Limits and timeouts

| What | Value | Name |
|---|---|---|
| Read or write without progress, on Linux | 2 s | `ioIdleTimeout` |
| Read or write in total, on Linux | 10 s, or the deadline of `ctx` if it is sooner | `ioTotalTimeout` |
| `Init`, for each of Wayland and X11 | 10 s | `ioTotalTimeout` |
| Paste without progress, on Wayland only after the content was replaced | 5 s | `pasteStallTimeout` |
| Password check of `Watch` on X11 | 3 tries of 1 s | `sensitiveTimeout` |
| Wait before `Watch` reconnects or repeats a failed read | 1 s | `wlReconnectInterval` |
| `Watch` checks for changes on macOS, and on X11 without XFIXES | 250 ms | `watchInterval` |
| Check if a write was replaced, on macOS | 1 s | in `writeAll` |

## 12. Known limitations and caveats

These are accepted. `clipx` is made for what [Homie](https://github.com/kaliv0/homie) needs and does not try to cover every rare case.

**All platforms**

- **Waiting for another call ignores `ctx`.** A call with a short deadline can still wait for one that is running.
- **`Formats` cannot report a failure.** An unreachable clipboard looks like an empty one.

**Linux**

- **Copied data is gone when the program exits**, unless a clipboard manager kept a copy.
- **`Init` keeps its first answer.** If the display server does not accept connections yet, `Init` fails or chooses X11, and stays with that.
- **Very quick copies can be missed** if they are replaced before `Watch` has read them.
- **An app that hangs** delays the next copy by a few seconds.
- **With several formats, `Watch` starts slowly** if the app that owns the clipboard hangs, as the watchers start one after another.

**X11**

- **A marked password can arrive as not sensitive** if its app quits right after copying, because another program may take over the content without the marker.
- **Text is exchanged only as `UTF8_STRING`.** Very old apps that ask for other names get nothing.
- **Some apps answer every request with their text**, for example `xclip`. `Read` with `FmtImage` can then return text.
- **Copies of an app that allows only one paste are marked as sensitive**, as `Watch` reads them twice.

**Wayland**

- **A copy can be incomplete.** If the app that owns the clipboard exits during the transfer, the part it sent looks like the whole content.
- **GNOME versions without a data-control protocol** are used through XWayland, with the X11 backend.

**macOS**

- **A copy that is replaced within 250 ms may not be seen.**
- **A marker that is added after the content can be missed**, if `Watch` reads in between.
