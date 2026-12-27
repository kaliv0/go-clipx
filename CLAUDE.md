# go-clipx

Go clipboard library for Linux (X11, Wayland) and macOS. Module `github.com/kaliv0/go-clipx`, package `clipx`. The current work is described in `CLIPBOARD_FORK.plan.md`.

## Workflow

Every plan step and every other non-trivial code change goes through this subagent pipeline. This is a standing request from the user to use subagents for it. Questions, docs and one-line fixes are done directly.

The main session does not write the code. It picks the scope, starts the stages, checks what they report and sums up for the user.

| Stage | Agent | Does |
|-------|-------|------|
| 1 | **Implementer** | Makes the change and adds or updates its tests. Runs build, vet and tests. |
| 2 | **Reviewer A** and **Reviewer B**, in parallel | Review critically. Neither sees the other's report. They report and do not edit. |
| 3 | **Implementer** again, same agent | Fixes the findings that the main session has confirmed. |
| 4 | **Finalizer** | Runs all checks. Does small polish: deduplication, naming, dead code, style. Runs the checks again after any edit. |

- **Reviewer A:** is it correct and complete? Compares with the plan step, looks for behavior changes, broken platforms, missing tests.
- **Reviewer B:** what can go wrong, and what is unnecessary? Locks, goroutines, deadlines, file descriptors, error handling, public API, excess code.
- The finalizer adds no features and does not change the public API or behavior.
- One plan step per run, unless the user groups steps.
- If a finding would change behavior, the public API or a plan decision, ask the user first.
- After the run, update the progress line in the plan. Tell the user what changed, the test results and what was left open.

### Skills

Each subagent starts by loading its skill:

- Implementer and finalizer: `ponytail:ponytail` (smallest change that fully solves the task).
- Reviewers: `ponytail:ponytail-review`.

Where a skill and this file or the plan disagree, this file and the plan win.

## Rules for every agent

- **Git:** read-only commands only. The user does all commits, branches, tags and pushes.
- **Stay in place:** use absolute paths, and `cd <dir> || exit 1` before anything that writes or deletes.
- **Backup:** before stage 1, the main session copies the working tree to a temp directory, because the work is uncommitted. It removes the copy after stage 4.
- **Experiments:** reviewers try things out in their own temp copy, never here.
- **Clipboard:** tests overwrite the real clipboard. Run them in Docker, or with `env -u DISPLAY -u WAYLAND_DISPLAY`.
- **Other repos:** `~/gopr/homie` and `~/gopr/go-fuzzyfinder` are read-only unless the step is about them.
- **Comments:** keep upstream comments. New ones are one line, only where the reason is not obvious, without `->` or `;`.
- **Unverified claims:** say what was run and what was not. macOS code can only be built and vetted here, not tested.

## Checks

Run independent ones in parallel.

```shell
CGO_ENABLED=0 go build ./... && CGO_ENABLED=0 go vet ./...
GOOS=darwin CGO_ENABLED=0 go vet ./...   # one known unsafe.Pointer warning in clipboard_darwin.go
env -u DISPLAY -u WAYLAND_DISPLAY go test -count=1 -race -run '^Test' .
hack/test-linux.sh      # X11, in Docker
hack/test-wayland.sh    # Wayland, in Docker
```
