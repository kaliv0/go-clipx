# go-clipx plan (standalone, stripped version of `golang.design/x/clipboard`)

**Status:** planned 2026-12-25. Changed 2026-12-27: first from vendoring into Homie to a GitHub fork, then to a standalone project set up like go-fzfx. Reviewed and corrected the same day. **Progress:** steps 1 to 4 are done. Step 5 has passed on Linux in Docker. CI on GitHub, including the first macOS test run, and a desktop session run are still open. Step 6 (homie) is next. This plan covers stripping only. The Wayland read deadline fix and event-driven watching are follow-ups (see "After this plan").

**Git:** you do all git and GitHub work (commits, branches, remotes, tags, pushes). The agent only edits files and runs builds and tests. The **Git (you)** notes below are for your own reference.

**Workflow:** each step runs through the subagent pipeline in `CLAUDE.md`.

## Repos and references

| Name in this plan | Path | Module | Package |
|-------------------|------|--------|---------|
| **clipx** | `~/gopr/clipboard` | `github.com/kaliv0/go-clipx` | `clipx` |
| **homie** | `~/gopr/homie` | `github.com/kaliv0/homie` | |
| **fzfx** (the pattern to follow) | `~/gopr/go-fuzzyfinder` | `github.com/kaliv0/go-fzfx` | `fzfx` |

GitHub repo: https://github.com/kaliv0/go-clipx (holds the initial commit). Each step says which repo it runs in. Paths without a prefix are relative to that repo. If you move the working copy to `~/gopr/go-clipx`, change the paths here.

What "same pattern as go-fzfx" means:

| go-fzfx | go-clipx |
|---------|----------|
| Own repo, not a GitHub fork, no upstream commits in its history | Same |
| Repo and module `go-fzfx`, package `fzfx`, imported without an alias | Repo and module `go-clipx`, package `clipx`, imported without an alias |
| Own versions, starting at `v0.1.0` | Same |
| `LICENSE` has both copyright lines | Same |
| README says "next iteration of" and links upstream | Same |
| Linux and macOS only | Same |
| `Makefile`, `.golangci.yml`, `AGENTS.md`, `.github/workflows/build.yml` | Same, with `errcheck` off and extra X11 and Wayland test setup in CI |
| Returns an error on unsupported platforms | Does not compile there (decision 9) |

Homie files worth reading while working on clipx:

| File | Why |
|------|-----|
| `~/gopr/homie/AGENTS.md` | Product overview, package map |
| `~/gopr/homie/ARCHITECTURE.md` | Section 7: clipboard backends. Section 15: open Wayland read bug |
| `~/gopr/homie/IMAGE_SUPPORT.plan.md` | API that must survive the strip |
| `~/gopr/homie/internal/clipboard/clipboard.go` | Main consumer (`Watcher`, `osClipboard`) |
| `~/gopr/homie/cmd/process.go` | Calls `Init` |
| `~/gopr/homie/clipboard-*-issue.md` | The three upstream issue drafts below |

## Context

Homie depends on `golang.design/x/clipboard` v0.11.0. Three upstream issues are drafted in the homie repo root:

| Draft | State in Homie |
|-------|----------------|
| `clipboard-watch-1s-poll-issue.md` | Worked around: `Watcher.poll` reads every 250 ms instead of using `Watch` |
| `clipboard-write-short-lived-cli-issue.md` | Worked around: the daemon owns the selection, and the CLI sends text over IPC (`WriteSelection`) |
| `clipboard-wayland-read-deadline-issue.md` | **Open:** native Wayland `Read` ignores ctx and holds the package lock |

Rather than wait on upstream, start go-clipx from the upstream code, delete what Homie can never use, and fix the open bug there.

Library facts (v0.11.0, commit `d95c794`):

- Linux is pure Go: hand-written X11 and Wayland wire clients, no cgo. macOS uses purego and objc, also no cgo.
- `clipboard.go`, `format.go`, `sensitive.go`, `files.go` and `dib.go` have no build tags. The backends do.
- `dib.go` (`imageToDIB`) is used only by `clipboard_windows.go`.
- `files.go` (uri-list helpers) is used by the X11, Wayland and Darwin backends for `FmtFiles`.
- External deps: `golang.design/x/x11` (X11 wire), `github.com/ebitengine/purego` (Darwin), `golang.org/x/image` (Darwin TIFF and Windows BMP), `golang.org/x/mobile` (Android backend and `cmd/gclip-gui`).
- Baseline: `CGO_ENABLED=0 go vet .` is clean on Linux. With `GOOS=darwin` it already reports `clipboard_darwin.go:207: possible misuse of unsafe.Pointer`.

Homie's current use: `Init`, `Read`, `Write`, `Sensitive`, `Format`, `FmtText`, `Data`.
The image plan also needs `FmtImage`, `Register`, `Formats`, `WriteAll`, and `FmtFiles` for image files copied in a file manager.

## Goal

- The clipboard code lives in `github.com/kaliv0/go-clipx`, package `clipx`. Homie no longer depends on `golang.design/x/clipboard`.
- Only Linux (X11, Wayland) and macOS remain. Windows, Android, iOS, JS, BSD and the no-cgo stub are gone.
- Behavior is unchanged. This plan renames and deletes code. It does not change logic. The only differences are the error text prefix (decision 3) and a Windows path case in `files.go` (step 4).
- MIT license and attribution are kept.

## Decisions

1. **Location:** a standalone repo, `kaliv0/go-clipx`, with its own history. It is neither a GitHub fork nor `homie/internal/sysclip`. The cost is that upstream fixes have to be ported by hand.
2. **Module path:** `github.com/kaliv0/go-clipx`. Homie must require a tagged release. A `replace` line in Homie's `go.mod` breaks `go install github.com/kaliv0/homie@latest`, so local testing goes through homie's `go.work`, which is already gitignored.
3. **Package name:** `clipx`. The error prefix follows it (`clipboard: unavailable` becomes `clipx: unavailable`). File names stay `clipboard_*.go`, which keeps them easy to compare with upstream. Homie drops its `gclip` alias and calls `clipx.Read` and so on.
4. **Starting point:** upstream v0.11.0, commit `d95c794`. The README records it. No `UPSTREAM.md`.
5. **Versioning:** the first release is `v0.1.0`. Upstream tags must never reach the new repo: `@latest` would pick upstream's `v0.11.0`, which declares the old module path.
6. **Platforms:** build tags `linux && !android` and `darwin && !ios`. Homie supports nothing else (`daemon.ErrUnsupportedPlatform`).
7. **Public API kept:** `Init`, `Read`, `Write`, `WriteAll`, `Item`, `Watch`, `Data`, `Sensitive`, `Format` and its constants, `Register`, `Formats`, `ReadAs`, `FmtFiles`, `ReadFiles`, `WriteFiles`, `Option`, error values. `Watch` stays because event-driven watching is a planned follow-up.
8. **Public API dropped in phase 2:** `FromPrimary` and `Loops`. Neither Homie nor the image plan uses them. They change backend code, so they go after phase 1 has worked on real sessions, in one commit each. `git revert` can then bring either one back.
9. **No unsupported-platform stub.** clipx does not build on other platforms, so Homie stops building on FreeBSD too, where its runtime guard refuses to run anyway.
10. **Tests and tools:** keep the Linux and Darwin tests, `tests/testdata/`, `hack/` and `cmd/gclip` (handy for manual checks). Drop `cmd/gclip-gui`, because it needs `x/mobile`.
11. **Comments:** upstream comments stay as they are. New or edited comments follow Homie's style: one line, no `->` or `;`.
12. **Go version and dependencies:** `go 1.27`, like Homie and fzfx. Bump `purego` to v0.11.3 and `x/image` to v0.49.0, the versions Homie already resolves, so that clipx tests what Homie ships. Those versions need Go 1.26 or later.
13. **Lint:** fzfx's golangci-lint setup with `errcheck` off, because upstream code would otherwise need many style-only edits. `make lint` must exit 0, and CI runs it.

## Phase 1: rename and strip

### Step 1: starting point (clipx)

**Git (you):**

- [x] Fresh history, without upstream's commits and tags.
- [x] `origin` points at `https://github.com/kaliv0/go-clipx.git`.
- [x] Untouched v0.11.0 files committed first (`c3fa430`).
- [ ] Commit `specs/` on its own: `git add specs/`. It was missed in the first commit, and step 3 deletes three of its files.

`*.md` is no longer in your global gitignore, so `git add -f` is not needed. The other side of that: `git add .` now also picks up this plan. Leave it out, or add it to `.git/info/exclude`.

### Step 2: rename module and package (clipx) - done

Checked: X11 and Wayland suites pass in Docker, and `go vet` output matches the original on Linux, macOS, Windows, FreeBSD and JS. macOS tests have not been run yet.

- `go.mod`: `module github.com/kaliv0/go-clipx`.
- Package clauses: `package clipboard` becomes `package clipx`, and `package clipboard_test` becomes `package clipx_test`.
- `clipboard.go:121`: drop the `// import "golang.design/x/clipboard"` comment.
- External tests, `example_test.go` and `cmd/gclip/main.go` (also its `go install` comment): new import path without an alias, and `clipboard.X` becomes `clipx.X`.
- Doc comments: `Package clipboard` and the `clipboard.X` code samples in `clipboard.go`, `format.go` and `sensitive.go`. Leave the word "clipboard" alone where it means the system clipboard.
- Error prefix: `ErrNoData` in `format.go`, `ErrUnavailable` and `ErrUnsupported` in `clipboard.go`.
- Leave the `[]byte("golang.design/x/clipboard...")` literals in `clipboard_test.go`. They are test payloads, not imports.
- Do not touch `golang.design/x/x11`. It is a separate dependency.

**Git (you):** commit after `specs/`, for example `renamed to go-clipx`.

### Step 3: delete files (clipx) - done

| Files | Reason |
|-------|--------|
| `clipboard_windows.go`, `dib.go`, `dib_test.go`, all `*_windows*_test.go`, `tests/testdata/image24bit.bmp` | Windows |
| `clipboard_android.go`, `clipboard_android.c` | Android |
| `clipboard_ios.go`, `clipboard_ios.m` | iOS |
| `clipboard_js.go`, `clipboard_js_test.go` | JS and wasm |
| `clipboard_bsd.go`, `*_bsd_test.go` | BSD |
| `clipboard_nocgo.go` | Stub for other platforms (decision 9) |
| `cmd/gclip-gui/` | Needs `x/mobile` |
| `tests/testdata/{android,ios,windows,linux,darwin}.png` | Screenshots used only by the `gclip-gui` README |
| `Dockerfile`, `tests/Makefile`, `tests/test-docker.sh` | Covered by `hack/test-linux.sh` |
| `.github/FUNDING.yml` | Upstream's funding links |
| `specs/mobile-remove-cgo.md`, `specs/web-support.md`, `specs/windows-event-driven-watch.md` | Dropped platforms |

Keep the rest of `tests/testdata/`: `clipboard_test.go`, `clipboard_custom_test.go` and `clipboard_tiff_darwin_test.go` read from it.

Check before each delete: `grep` for symbols that are defined only in the deleted file and used elsewhere.

### Step 4: fix build tags, leftovers, deps and CI (clipx) - done

- Every `(linux || freebsd || openbsd || netbsd) && !android` line becomes `linux && !android`: `clipboard_x11.go`, `clipboard_wayland.go` and 9 test files.
- Remove `runtime.GOOS` branches for dropped platforms: `clipboard_x11.go:95` (always Linux now), `files.go:60` and `:92` with `hasDriveLetter`, and the matching cases in the tests.
- `files.go` note: without `hasDriveLetter`, a path like `C:/x` is no longer turned into a file URI on Linux. This is the one small behavior change, and it does not matter there.
- `sensitive.go:59-63`: delete `windowsExcludeFormat` and `windowsOptOutFormats`. Move `darwinSensitiveTypes` into `clipboard_darwin.go`, its only user, so that Linux lint does not report it as unused.
- Delete the no-cgo leftovers. Staticcheck misses them because tests use them: `errNoCgo` (`clipboard.go`), `ErrCgoDisabled` (`export_test.go`), `degradesWithoutCgo`, `TestClipboardNoCgo` and the `no-cgo` subtest (`clipboard_test.go`), `TestSensitiveUnsupported` (`clipboard_sensitive_test.go`).
- Remove doc comments about dropped platforms from `clipboard.go`, `format.go`, `sensitive.go`, `files.go`, `clipboard_x11.go` and `clipboard_wayland.go`. Delete only, unless a sentence no longer reads correctly.
- `README.md`: replace with a short one in the go-fzfx style. It says clipx is a next iteration of [golang-design/clipboard](https://github.com/golang-design/clipboard), based on v0.11.0 (`d95c794`), and lists what was removed and the supported platforms.
- `LICENSE`: add `Copyright (c) 2026 kaliv0` above the existing Changkun Ou line. Keep that line and the per-file copyright headers.
- `cmd/gclip/README.md`: new install path. `tests/testdata/README.md`: drop the BMP section, `clipboard.Register` becomes `clipx.Register`.
- `.gitignore`: drop the `gclip-gui` lines, add `go.work` and `go.work.sum`.
- Add `Makefile` and `.golangci.yml`, copied from fzfx without the chaos target, and a short `AGENTS.md`. In `.golangci.yml`, disable `errcheck` and exclude the known `unsafe.Pointer` finding at `clipboard_darwin.go:207`. Fix or exclude the few findings that remain, one by one.
- `go.mod`: `go 1.27` and the two dependency bumps (decision 12). Same Go version as default in both `hack/` scripts.
- `go mod tidy`. `golang.org/x/mobile` and `x/exp/shiny` should be gone.
- `.github/workflows/clipboard.yml`: rename to `build.yml` (`name: build`), then remove the `wasm_test`, `windows_386_build`, `freebsd_build`, `openbsd_build` and `freebsd_wayland_test` jobs, `windows-latest` with its test step, and the `gclip-gui` build line. Keep the Linux and macOS matrix and `wayland_test`. Also remove `libegl1-mesa-dev` and `libgles2-mesa-dev`, which look needed only by `gclip-gui`.
- Same file, bring it in line with fzfx: `checkout@v7`, `setup-go@v7` with `go-version-file: go.mod`, `go mod verify`, the golangci-lint step, and `-race` where cgo is on.
- `hack/test-linux.sh`: run the `CGO_ENABLED=0` tests under `xvfb-run` too, and drop the "nocgo path" label. Without a display most clipboard tests skip.
- `ext-data-control`: the default sway in `hack/test-wayland.sh` offers only the older `zwlr` protocol. `SWAY_SUITE=sid hack/test-wayland.sh` installs a newer sway and tests `ext-data-control`. Not in CI, because Debian sid can break at any time.
- Beyond the original list: removed `x11Write` (unused), `export_test.go` (its debug switch never worked) and `libx11-dev` (not needed), and moved `x11SensitiveTarget` into `clipboard_x11.go`.

**Git (you):** commit, for example `stripped to linux and darwin`.

### Step 5: verify (clipx)

- `go build ./...`, `go vet ./...`, `env -u WAYLAND_DISPLAY go test -race .` in a desktop session (this overwrites your clipboard). GNOME sets `WAYLAND_DISPLAY` but offers no data-control, so the Wayland tests would fail there.
- `GOOS=darwin CGO_ENABLED=0 go vet ./...`: only the baseline `unsafe.Pointer` warning is expected.
- Staticcheck for both platforms. `go run` with `GOOS=darwin` fails, because it builds the tool itself for macOS:

```shell
go install honnef.co/go/tools/cmd/staticcheck@latest
CGO_ENABLED=0 staticcheck ./...
GOOS=darwin CGO_ENABLED=0 staticcheck ./...
```

- Delete unused helpers only if **both** runs report them. For example, `x11SensitiveTarget` looks unused on macOS, but Linux needs it.
- `hack/test-linux.sh` (X11) and `hack/test-wayland.sh` (headless sway), both in Docker or Podman.
- `make lint` exits 0.

**Git (you):** push, then check that CI is green on Linux, macOS and Wayland.

### Step 6: try it in Homie before tagging (homie)

**Git (you):** create a homie branch first.

- In `internal/clipboard/clipboard.go`, `internal/clipboard/clipboard_test.go` and `cmd/process.go`: import `github.com/kaliv0/go-clipx` without an alias, and change `gclip.` to `clipx.`. Run `gofmt -w` on them, because the import order changes.
- Find out where the image support code is. `IMAGE_SUPPORT.plan.md` says "implemented, not committed", but the review did not find it in homie. If it is elsewhere, it needs the same rename.
- Add clipx to the existing `go.work`. Do not recreate or delete that file, because it also holds your local go-fzfx `replace`:

```shell
cd ~/gopr/homie
go work use ../clipboard
```

- `go build ./...` and `go test -race ./...`. Leave `make all` for step 7, because `go mod tidy` ignores the workspace and fails until clipx is tagged.
- Install the new build and restart the daemon before any manual check. `homie start` launches the `homie` on your `PATH`, so `./homie start` would test the old library:

```shell
go install .
homie restart
go version -m "$(which homie)" | grep clipx   # must print a line
```

- Manual checks, same steps on each target. If you have no VM or Mac at hand, note that the target was covered only by CI:

| Session | Backend | Checks |
|---------|---------|--------|
| GNOME Wayland (your machine) | X11 via XWayland | copy in an app shows up in `homie history`, select writes back, `--paste` works, password manager copy is skipped (Sensitive) |
| Sway or KDE (VM) | Wayland data-control | same |
| macOS | Darwin | same |

### Step 7: release and switch over

**Git (you), in clipx:**

- [ ] Everything is on `main` and pushed.
- [ ] `git tag v0.1.0 && git push origin v0.1.0`. Push only this tag, not `--tags`. Do not move it afterwards, because the Go module proxy caches it.

Then in homie:

```shell
go work edit -dropuse=../clipboard
go get github.com/kaliv0/go-clipx@v0.1.0
make all
GOWORK=off go test ./...   # tests without the local workspace, so with the published go-fzfx too
go install .
homie restart
```

- Confirm that `golang.design/x/clipboard` and `golang.org/x/mobile` are gone from `go.mod`, and that it has no `replace` line.
- Update the docs listed below.

**Git (you), in homie:** commit `go.mod`, `go.sum`, the three Go files and the docs, for example `switched to go-clipx`.

- [ ] Merge the branch and check that CI is green.
- [ ] Tag and publish a homie release. Until then `homie@latest` still uses the old library.
- [ ] Decide whether to commit `ARCHITECTURE.md` and `IMAGE_SUPPORT.plan.md`. The review found them untracked in homie.
- [ ] Delete `~/gopr/homie/CLIPBOARD_FORK.plan.md`, an outdated copy of this plan.

### If something goes wrong

- Homie misbehaves: revert the homie commit (**Git, you**), then `go install .` and `homie restart`. This brings back `golang.design/x/clipboard`.
- A clipx release is bad: publish `v0.1.1` with a `retract v0.1.0` line in `go.mod`. Never move a published tag.

## Phase 2: remove `FromPrimary` and `Loops` (clipx)

Only after phase 1 has worked in Homie for a while. Released as `v0.2.0`.

1. Remove `FromPrimary`, the `selPrimary` paths and `clipboard_primary_*` tests.
   **Git (you):** commit on its own.
2. Remove `Loops`, its config field and `clipboard_loops_*` tests.
   **Git (you):** commit on its own.
3. Delete `specs/primary-selection.md` and `specs/limited-serves.md` with the matching commit, and update the README.
4. Rerun the step 5 and step 6 checks.

To bring one back, `git revert` its commit. The more the Linux backends change in between (see below), the more likely that needs manual fixing. The original code is always in the first commit.

`FmtFiles`, `ReadFiles`, `WriteFiles` and `files.go` stay, because the image plan needs them.

## After this plan (separate plans)

1. **Wayland read deadline (clipx):** no Wayland call may wait forever while holding the package lock.
   - Pass `ctx` through `read` → `wlRead` → `wlReadSelection` → `wlReceiveOffer`, and call `r.SetReadDeadline` on the pipe with the X11-style ceiling.
   - Do the same for `wlSelectionMIMEs`, which `Sensitive` and `Formats` use. Homie calls `Sensitive` on every new copy.
   - Set a deadline on the compositor socket too (`readEvent`), and report a timeout as `ErrUnavailable`.
   - `wlWatch` also calls `wlReceiveOffer`. Closing the socket on cancel does not unblock that pipe, so `Watch` can hang as well. Item 2 depends on this.
   - Add a test with a writer that never closes, for `Read`, `Sensitive` and `Watch`. Release it, bump Homie, then update section 15 of `~/gopr/homie/ARCHITECTURE.md`.
2. **Event-driven watch (clipx, then homie):** use `wlWatch` on native Wayland, and XFixes selection events on X11. `golang.design/x/x11` v0.2.0 has no XFixes support, so that wire code has to be written first. This could replace the 250 ms poll in Homie's `internal/clipboard`.
3. **Upstream drafts (homie):** delete the three `clipboard-*-issue.md` files once their fixes are in clipx. Sending the Wayland fix upstream would need a separate fork of `golang-design/clipboard`, because clipx shares no history with it.

## Homie docs to update in step 7

- `AGENTS.md`: list go-clipx next to go-fzfx.
- `ARCHITECTURE.md`: replace references to `golang.design/x/clipboard` with `github.com/kaliv0/go-clipx`, `gclip` with `clipx`, and add a short note on why clipx exists.
- `IMAGE_SUPPORT.plan.md`: same changes.
- Leave `VERBOSE_DECOMMISSION.plan.md` and `SESSION-clipboard-ipc-watch.md` as they are. They name the old library, but as history.
