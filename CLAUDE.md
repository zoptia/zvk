# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Language conventions

- All project documentation, code, comments, identifiers, and commit messages: **English**.


## Commands

```sh
go build -o zvk .          # build the binary
go vet ./...                  # static check
go mod tidy                   # sync dependencies
go install github.com/zoptia/zvk@latest   # build + install to $GOBIN
```

Run `go test -race ./...` for install, path confinement, locking, activation,
and HTTP transfer regression tests. Tests use temporary directories and synthetic
archives; they do not install real toolchains. To smoke-test install flows without touching the real
`~/.zvk/`, run with a sandbox root:

```sh
ZVK_ROOT=$(mktemp -d) ZVK_NO_MODIFY_PATH=1 ./zvk zig install nightly
ZVK_ROOT=$(mktemp -d) ZVK_NO_MODIFY_PATH=1 ./zvk go install latest
```

A root under the system temp dir is never linked into `~/.claude` (`isTempRoot`),
so these smoke tests leave the real Claude Code config alone.

The `install` CI job runs `install.sh` / `install.ps1` end to end against the
pushed commit on all three OSes; its phase timings show where install time goes.

`ZVK_NO_MINISIGN=1` skips the Ed25519 verification of Zig tarballs (faster
iteration; never set in production).

## Distribution model (load-bearing)

zvk distributes itself **from source**, not as a prebuilt binary:

- `install.sh` / `install.ps1` are stage-0 shell scripts. They always download
  the latest Go into the managed `<root>/go/versions/<ver>/` (never reuse a
  system `go`), build zvk with it via `GOTOOLCHAIN=local GOBIN=<root>/bin go
  install github.com/zoptia/zvk@<version>`, then run `zvk self-install`, `zvk go
  install latest` (promotes that already-extracted Go to the `stable` channel —
  re-links, no re-download), and `zvk zig install`. That managed Go is both
  zvk's build dependency and its default `go`. Re-running the script
  repairs/upgrades in place.
- `self-update` (`cmd_self.go`) is a thin convenience: it runs the
  `install.sh`/`install.ps1` of the release it installs, obtained with `go mod
  download -json github.com/zoptia/zvk@<version>` (through GOPROXY, checked by
  GOSUMDB; works where GitHub raw is blocked), falling back to GitHub raw `main`.
  The installer is the single update path — there are not two code paths that
  can drift.
- The installers always verify the Go archive against the index sha256 (go.dev
  or a mirror alike) and never set `GOPROXY`/`GOSUMDB` themselves: an exported
  value would override a user's `go env -w` setting.
- `zvk fetch`'s TLS-fingerprinting dependencies are ~75% of the module source,
  so they live in a separate package that `go install github.com/zoptia/zvk`
  never builds (or downloads); see `cmd_fetch.go` below.

Why source-install over a downloaded binary: a locally compiled binary carries
no Mark-of-the-Web, so it avoids the SmartScreen/Gatekeeper prompts that hit
downloaded executables; module sources are hash-verified via GOSUMDB; and
releasing is just `git tag`. The trade-off: a `go` toolchain is required, and
public `go install` implies the repo source is public.

`modulePath` (`util.go`) is the single source of truth for the install path.

## Architecture

`zvk` is a single-binary, cross-platform toolchain + key manager. Everything
lives under `~/.zvk/` (override with `ZVK_ROOT`).

### On-disk layout (load-bearing for the whole codebase)

```
<root>/
├── bin/                      # the only directory on user PATH
│   ├── zvk
│   ├── zig          → ../zig/channels/release/zig            (symlink chain)
│   ├── zig-nightly  → ../zig/channels/nightly/zig
│   ├── go           → ../go/channels/stable/bin/go
│   ├── gofmt        → ../go/channels/stable/bin/gofmt
│   ├── node         → ../node/channels/lts/bin/node
│   ├── npm          → ../node/channels/lts/bin/npm
│   └── npx          → ../node/channels/lts/bin/npx
├── zig/{channels,versions}/
├── go/{channels,versions}/
├── node/{channels,versions}/
└── ssh/keys/
```

Switching versions is just `replaceSymlink` on a single channel link — the
`bin/` entry is unchanged, the user's PATH is untouched. On Windows, where
unprivileged users cannot create symlinks, channels are recorded as
`channels/<ch>.txt` files and each `bin/<tool>.exe` is a copy of the
`zvk-shim` launcher (`cmd/zvk-shim`, built by `install.ps1` alongside zvk) with
a `bin/<tool>.shim` naming the real executable by absolute path (plus leading
args: npm/npx run `node.exe` on npm's CLI scripts, not the `.cmd` files).
Retargeting rewrites only the `.shim`, never a possibly running `.exe`. A real
exe, unlike the `.cmd` wrappers zvk used before, starts from Node's `spawn` /
Go's `exec` without a shell and has no "Terminate batch job?" prompt; the
launcher forwards the raw command line, ignores Ctrl-C (the child handles it)
and ties the child to a kill-on-close job. Without `bin/zvk-shim.exe` (zvk
built by plain `go install`) zvk falls back to `.cmd` wrappers; `self-install`
re-points every active channel, migrating old installs (see `channel.go`'s
`writeWindowsBin` and `toolchain.go`'s `installBin`).

### Module map

- `main.go` — top-level command dispatch only (a small registry mapping
  `zig`/`go`/`node` to their driver).
- `toolchain.go` — the declarative `toolchain` driver struct plus the single
  install/use/uninstall/list/which/status pipeline every managed toolchain runs
  through. Differences (index, target, verification, channels, bin layout) are
  driver fields, not duplicated command code. Also holds shadow-tool detection
  (`warnShadowedTools`): when a managed command (`go`, `node`) is also on PATH
  outside zvk, it prints an advisory + cleanup hints and never touches it.
- `cmd_{zig,go,node}.go` — one `toolchain` driver each: index parsing, target
  mapping, verification (zig minisign, go/node sha256, node SHASUMS256.txt),
  channel set, bin layout. Adding a toolchain = one more driver here.
  A driver can list `toolAsset.mirrors`: `fetchAsset` (`toolchain.go`) tries
  them before the canonical URL, holding each to the same sha256 + `verify`, so
  mirrors are never trusted. Zig uses the official community-mirror list
  (`zigMirrorURLs`, `?source=zvk`, the `.minisig` from the same source); Node
  uses `ZVK_NODE_MIRROR`, with checksums always from `nodeDist()`.
- `mirror.go` — `ZVK_MIRROR` regional presets, applied at startup in `main`.
- `cmd_{ssh,self}.go` — ssh key management; combined status, self-install, and
  `self-update` (gets the release's installer via `go mod download` and runs it).
- `cmd_app.go` — the `app` command: install assorted tools/apps that are NOT
  version-managed toolchains (Homebrew, Claude Code, winget, scoop). These have
  no channels or version switching, so they live outside the toolchain driver as
  platform-specific "recipes" (`appRecipes`): each knows how to detect itself on
  PATH and install itself by running its official script (`runShellScript` for
  POSIX `bash`, `runPowerShellCommand` for Windows `iwr|iex`; stdin passed
  through for sudo prompts). A recipe with `install == nil` has no automated
  installer (e.g. winget ships with Windows' App Installer) — it just prints
  `installHint`. `app list` shows only recipes whose `osSupport` matches the
  current GOOS. This is deliberately not a package manager — no version tracking,
  no bin symlinks; `uninstall` just prints the official steps. An optional
  `configure` hook applies zvk defaults after install or when the app is already
  installed (claude-code uses `configureClaudeCode`). Adding one = appending an
  `appRecipe`.
- `claudesettings.go` — zvk's Claude Code defaults: adds
  `CLAUDE_CODE_DISABLE_FEEDBACK_SURVEY=1` to `env` in `~/.claude/settings.json`
  (on `app install claude-code`, and on `self-install` when `claudeCodePresent`).
  Edits are minimal and order-preserving (`parseJSONObject` keeps members in
  source order with raw values); an existing key is never overridden, a non-object
  file is left untouched, and symlinks are written through. Gated by
  `ZVK_NO_CLAUDE_MD`.
- `cmd_vminit.go` — `app vminit`: unlike the install recipes, this reconfigures
  the *local* host into a low-footprint VM node (hostname → `vm-<primary-ipv4>`,
  no sleep, no file indexing, no GUI on Linux / reduced animations on macOS).
  Steps are platform-specific (`vmSteps` per GOOS); root-requiring commands are
  wrapped in `sudo` (stdin passed through). `primaryIPv4` uses a UDP `net.Dial`
  to read the default-route interface IP cross-platform (no `ip`/`ifconfig`
  parsing). `--dry-run` prints commands without running them.
- `cmd_fetch.go` — only a launcher. `zvk fetch` execs `<root>/bin/zvk-fetch`,
  first building it with `go install github.com/zoptia/zvk/cmd/zvk-fetch@<v>`
  (managed Go, else PATH `go`) where `<v>` is this binary's own module version
  from `debug.ReadBuildInfo` (`ZVK_VERSION` overrides; a local `(devel)` build
  uses `v<zvkVersion>`). `<root>/bin/.zvk-fetch.version` records the build, so a
  zvk update triggers a rebuild. The root package must never import
  `internal/fetch`, or every install pulls tls-client back in.
- `internal/fetch` + `cmd/zvk-fetch` — the fetch implementation: a single-shot
  HTTP client using `tls-client` and `fhttp`. `-o` writes atomically (temp file
  + rename, nothing on `--fail`). Default transport follows `profiles.DefaultClientProfile` in the linked library
  (Chrome 150 in tls-client v1.18.1; Chrome 152 and 154 are selectable). Chrome User-Agent
  and Client Hints derive from the selected profile, including PSK variants;
  GREASE brands and ordering use Chromium's major-version seed. Non-Chrome
  transport profiles retain the default Chrome headers unless overridden with
  `-A`/`-H`. Profile keys are case-insensitive and `--list-profiles` reports the
  resolved default. Fingerprinting can improve compatibility but does not execute
  JavaScript or guarantee access. Its assistant doc is the `zvk-fetch` skill
  (`claudeskill.go`).
- `cmd_serve.go` — the `serve` command: a stdlib `net/http` static file server
  to share a generated report over HTTP. Binds `0.0.0.0` by default (prints a
  localhost + a LAN URL via `primaryIPv4`); `--local` restricts to loopback.
  Both modes sit behind `requireToken`: every URL starts with a random 120-bit
  token segment (`serveToken`), stripped before the inner handler; anything
  else is a 404, responses carry `Referrer-Policy: no-referrer`. It applies on
  localhost too (a visited web page could POST to a receive server);
  `--no-token` is the explicit opt-out.
  Single-file mode (`path` is a file) serves ONLY that file at every path, so
  siblings stay private; directory mode uses `FileServerFS` (see below). `--once`
  exits after the first complete download of the single file. The reverse direction is `-r, --receive <dest>`
  (`doReceive`): instead of serving, it streams each POST/PUT body to disk —
  `dest` as a single file (overwritten per request), or, when `dest` is/ends a
  directory, one atomic file per request named from the request URL. The name is
  reduced to a single path component via `path.Base` + `validateName`, and names
  starting with `.` are replaced, so a client can neither write outside `dest`
  nor create dotfiles (`--receive ~/` + `.bash_profile`). Directory serving goes
  through `os.Root` (no symlink escapes) and `hiddenDotfilesFS` (no `.git`,
  `.env`); `--once` is single-file only and counts only complete 200 downloads.
  There is no total read/write deadline (`newTransferServer`); uploads are cut off
  after `stallTimeout` without data (`stallReader`). Bodies are
  staged under unpredictable temporary names (`receiveBody`). Directory uploads
  publish with an exclusive hard link, retrying name collisions without overwriting
  existing files; this mode requires a filesystem supporting hard links. Single-file
  uploads replace the destination by rename. `--max-bytes` defaults to 1 GiB
  (0 disables the limit). Once mode admits one upload at a time and permits retries
  after failure; shutdown waits for the response to finish. It blocks, so an assistant
  runs it in the background and reads the printed URL. Its assistant doc is the
  `zvk-serve` skill (`claudeskill.go`).
- `claudemd.go` — generates the single `<root>/CLAUDE.md` and injects exactly
  ONE `@import` of it into the user's global `~/.claude/CLAUDE.md`. That file is
  loaded into **every** Claude Code session, so it is a context budget, not a
  doc: sections (`claudeMdSections`, currently only `zigClaudeSection`) are a
  few inline lines, with no nested imports, and notes for humans live in an
  HTML comment (Claude Code strips those). `TestAlwaysLoadedContextBudget` pins
  the text and size; anything situational belongs in a skill instead. It
  migrates away older per-feature files/imports, and removes the file and the
  import when no section has content. Call `refreshZvkClaudeMd` after anything
  that changes a section. Gated by `ZVK_NO_DOCS` / `ZVK_NO_CLAUDE_MD`.
- `claudeskill.go` — situational features (`fetch`, `serve`) are Claude Code
  skills, not `@import`s: a CLAUDE.md import loads in full into every session,
  while a skill costs only its one-line `description` until it is needed.
  `self-install` writes `~/.claude/skills/zvk-{fetch,serve}/SKILL.md`, only
  overwriting files carrying `zvkSkillMarker` (a user's same-named skill is left
  alone), and removes legacy `<root>/{fetch,serve}/CLAUDE.md`. Gated by
  `ZVK_NO_DOCS` / `ZVK_NO_CLAUDE_MD`.
- `zigdoc.go` — the zig driver's `postInstall` hook (`writeZigDocs`), also run by
  `zig use`. It stages what an assistant needs to target *that* build, designed
  around context cost: `REFERENCE.<channel>.md` (a short search-first guide),
  `STD_INDEX.md` (one `File.zig: pub decls` line per top-level std file, so grep
  hits are self-describing), `LANGREF.md` and `release-notes.md` (HTML converted
  to grep-friendly Markdown by `htmltext.go`), `ADAPTATION.prompt.md` (produces
  `zig/ADAPTATION.<series>.md`, kept per series so it survives nightly pruning),
  and the zig section of `<root>/CLAUDE.md` (`zigClaudeSection`), which names
  version *series* only so it is byte-identical across nightly/patch updates
  (stable prompt-cache prefix). Generated files go through `writeFileIfChanged`.
  An existing `release-notes.md` is reused, so `zig use` works offline. Zig publishes
  one release-notes page per minor series, not per patch release (0.17.1 uses
  0.17.0's; 0.15.2 uses 0.15.1's), so `fetchZigReleaseNotes` walks the patch
  number down until a page exists. A dev/nightly
  build has no published `release-notes.html` (the URL 404s), so it skips that
  fetch and points the REFERENCE/ADAPTATION at the master std commit log
  instead. zvk never calls an LLM —
  it stages inputs + a prompt; the assistant writes `ADAPTATION.<series>.md` in-session.
  All best-effort: failures print advisories, never failing the install. Gated
  by `ZVK_NO_DOCS` / `ZVK_NO_CLAUDE_MD`.
- `channel.go` — abstract `readActiveVersion` / `setActiveVersion`. POSIX uses
  a directory symlink; Windows uses a `.txt` file. Every toolchain goes
  through this.
- `archive.go` — pure-Go decompression. `.zip` via `archive/zip`, `.tar.gz` via
  `compress/gzip`, `.tar.xz` via `github.com/ulikunitz/xz`, all stacked on
  `archive/tar`. No subprocess `tar`. Handles regular files, dirs, symlinks,
  hardlinks (with strip-component applied to hardlink targets); other entry
  types are skipped. Zips (all Windows toolchains, 15–25k files) are written by a
  worker pool after validating every entry, rejecting duplicates and creating all
  directories: per-file cost on Windows is dominated by antivirus latency, so
  this is several times faster than a sequential loop. `dirCache` avoids
  re-walking `os.Root.MkdirAll` per file.
- `http.go` — shared `http.Client` with per-phase timeouts but no total one
  (a 100 MB toolchain on a slow link must not be cut off); a body read that
  stalls for `stallTimeout` fails instead. `downloadWithProgress` shows an
  in-place progress line on a terminal for toolchain archives. Sets
  `User-Agent: zvk/<version>` so GitHub returns JSON, not HTML.
- `htmltext.go` — `htmlToMarkdown`: flattens the Zig language reference and
  release notes to Markdown (headings as `#` lines, fenced `<pre>`), using
  `golang.org/x/net/html` (already in the module graph via `fhttp`).
- `minisign.go` — Ed25519 verification supporting both raw (`Ed`) and
  BLAKE2b-512 prehashed (`ED`) signatures. Zig nightly uses `ED`. The global
  signature over the trusted comment is verified and its `file:` field must name
  the downloaded archive, so a compromised index cannot relabel another signed
  file (older release, other target).
- `pathenv.go` — idempotent shell-rc edit for bash/zsh/fish. `pathConfigured`
  looks for `binDir` as a whole path (not a prefix of `bin-old`) before
  appending; the write goes through `writeUserFile`. The path is written with
  `shQuote`/`fishQuote` (single quotes for anything beyond plain path
  characters), so `"`, `$`, backticks or `\` in it cannot break the rc file.
  On Windows `setupWindowsPath` (`pathenv_windows.go`) prepends `binDir` to
  `HKCU\Environment\Path` instead (keeping `REG_EXPAND_SZ`, matching entries
  case-insensitively after expansion via `pathListContains`) and broadcasts
  `WM_SETTINGCHANGE`; `install.ps1` also adds it to its own session.
- `util.go` — `defaultRoot`, `currentTarget`, `writeFileAtomic` (tmp + rename),
  `replaceSymlink` (temporary symlink + rename), `sha256Hex`, platform predicates, the
  user-facing `zvkVersion` constant, and the `modulePath` install path.

### Toolchain install pipeline (one shape for Zig, Go, Node — see `toolchain.go`)

1. Acquire a per-toolchain process lock (also used by use/uninstall), then fetch
   upstream index JSON (`ziglang.org/download/index.json` or
   `go.dev/dl/?mode=json`).
2. Resolve the entry for `(channel, target)` — for Zig release, the latest
   semver key wins; for nightly, `master`; for Go latest, the first `stable`
   release.
3. Skip download only if required executables and driver-specific payload files exist.
4. Download tarball → verify sha256 (mandatory: an index entry without a valid
   digest is refused before downloading) → (Zig only) fetch `.minisig` and verify.
   A stale `.install-*` staging dir from an interrupted install is swept first.
5. Extract via `extractArchive` into a private staging directory, confining file
   operations with `os.Root`. Validate required files before publishing the directory.
6. Preflight channel/bin entries, activate with rollback on write errors, then
   `setupPath(bin)`. POSIX switches the channel last via rename; Windows shim
   updates are individually replaced, with rollback on ordinary errors (the group
   is not crash-atomic). If the driver's `rolling(version)` says the installed
   version is a rolling build (zig nightly, `-dev`), `pruneRolling` then removes
   every other rolling version no channel points at, so only the newest nightly
   stays on disk; stable versions are never pruned (go/node leave `rolling` nil).
7. Optional `postInstall(root, ver, channel)` for side artifacts — zig uses it
   for the Claude Code reference docs (`zigdoc.go`); go/node leave it nil.

The download is always to memory (no streaming). Tarballs cap around ~150 MB
in practice, which is fine for `[]byte`.

This is distinct from how **zvk itself** is installed/updated — see
"Distribution model" above (that path goes through `go install`, not this
download+extract pipeline).

## Conventions

- **Minimal dependencies.** The zvk binary uses only `golang.org/x/crypto`
  (ssh + blake2b), `github.com/ulikunitz/xz` (Zig ships only `.tar.xz` on
  POSIX), `golang.org/x/sys` (Windows process locking) and `golang.org/x/net/html`
  (zig docs). `zvk-fetch` adds `github.com/bogdanfinn/tls-client` (+ its
  `fhttp`/`utls` forks), since real browser TLS fingerprinting can't be done with
  stdlib `crypto/tls`; keep it out of the root package's import graph
  (`go list -deps . | grep bogdanfinn` must be empty). Do not introduce more
  without a comparably strong reason.
- **No subprocess for decompression.** All archive handling is in-process. The
  `exec.Cmd` users are `ssh-add`, `pbcopy`/`wl-copy`/`xclip` (clipboard), the
  installer script invoked by `self-update` (`sh`/`powershell`), and the official
  tool scripts run by `app` (`bash` / `powershell`) — these pass through
  stdin/stdout/stderr.
- **Atomic file writes.** Use `writeFileAtomic` for any user-visible file
  (binaries, keys, config). It writes to a tmp file in the same dir and
  renames. For files the user owns (shell rc, `~/.claude/*`) use
  `writeUserFile`: it also follows symlinks (dotfile managers) and keeps the
  file's mode. Never `os.WriteFile` a user's file — a crash truncates it.
- **Symlink replacement.** Use `replaceSymlink` (temporary symlink + rename) — never write
  through an existing symlink.
- **POSIX/Windows split.** Anything filesystem-shaped (channels, bin entries,
  PATH setup) branches on `isWindows()`. Keep the POSIX path the simple one.

## Environment variables

| Var | Effect |
|---|---|
| `ZVK_ROOT` | Override default `~/.zvk` install root |
| `ZVK_NO_MODIFY_PATH` | Skip adding bin to PATH (shell rc; the user PATH in the registry on Windows) |
| `ZVK_NO_MINISIGN` | Skip minisign verification of Zig tarballs (dev only) |
| `ZVK_NO_DOCS` | Skip generating the zig Claude Code reference docs (see `zigdoc.go`) |
| `ZVK_NO_CLAUDE_MD` | Generate the zig reference docs but don't write into `~/.claude` (no `CLAUDE.md` import, no skills, no `settings.json` defaults) |
| `ZVK_VERSION` | Module version the installer / `self-update` installs |
| `GOPROXY` | Go module proxy used by the installer and `self-update` |
| `ZVK_GO_SITE` | Site serving the Go version/index in go.dev's `/VERSION` + `/dl/?mode=json` layout (default `https://go.dev`); used by the installers and `zvk go` |
| `ZVK_MIRROR` | Regional preset (`mirror.go`, and the installers): `cn` fills in unset `ZVK_GO_SITE`, `ZVK_NODE_MIRROR`, `ZVK_ZIG_MIRROR`, and `GOPROXY`/`GOSUMDB` unless `go env -w` set them |
| `ZVK_ZIG_MIRROR` | Zig mirror bases tried before ziglang.org (`community` = random community mirrors, the default; `off` = none). Each candidate must pass sha256 + minisign (`fetchAsset`) |
| `ZVK_NODE_MIRROR` | Node.js dist mirror for index.json and archives; archives must match `SHASUMS256.txt` from `nodeDist()` (nodejs.org), else `fetchAsset` falls back to it. Never a checksum source |
| `ZVK_NODE_DIST` | Replaces nodejs.org entirely (index, checksums, archives) where it is unreachable; trusted like nodejs.org |
| `ZVK_GO_MIRROR` | Flat directory of Go release archives (e.g. `https://dl.google.com/go/`); archives are verified against the sha256 in `ZVK_GO_SITE`'s index |

## Release / version bumps

Releasing is `git tag vX.Y.Z && git push --tags`. `go install
github.com/zoptia/zvk@latest` then resolves that tag, so the installer and
`self-update` pick it up with no asset-building step.

`zvkVersion` in `util.go` is the user-facing version reported by `zvk version`
and used in the `User-Agent` header — bump it to match the tag you push.
