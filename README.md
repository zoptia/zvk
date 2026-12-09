# zvk

Cross-platform multi-toolchain version manager and SSH key manager, written in
Go. Single binary, runs on macOS, Linux, and Windows. Everything lives under
`~/.zvk/` (override with `ZVK_ROOT`).

```
zvk zig  install           # install the latest stable zig
zvk zig  install nightly   # install the latest nightly zig
zvk go   install           # install the latest stable go
zvk node install           # install the latest LTS node
zvk ssh  keygen            # generate an ed25519 keypair
```

## Install

zvk installs itself **from source**: the installer always downloads the latest
Go into the directory zvk manages (`~/.zvk/go/versions/<ver>/`) — never reusing
a system `go` — then builds zvk with it via `go install
github.com/zoptia/zvk@latest`. That same Go becomes zvk's default `go`. The
resulting binary is compiled locally — it carries no Mark-of-the-Web, so it
avoids the SmartScreen/Gatekeeper prompts that hit downloaded executables, and
its sources are hash-verified through `sum.golang.org` (GOSUMDB).

If a non-zvk `go` (or `node`) is already on your PATH, zvk leaves it untouched
and prints an advisory with the command to remove it — zvk's own `bin/` is
prepended to PATH, so the managed copy wins in new shells regardless.

### macOS / Linux

```sh
curl -fsSL https://raw.githubusercontent.com/zoptia/zvk/main/install.sh | sh
```

### Windows (PowerShell)

```powershell
irm https://raw.githubusercontent.com/zoptia/zvk/main/install.ps1 | iex
```

The installer puts the `zvk` binary into `~/.zvk/bin/`, adds that directory to
your user PATH (and to the current PowerShell session), promotes the freshly downloaded Go to the `stable` channel, and runs `zvk
zig install` to pull the latest stable Zig.

On Windows, commands in `bin\` (`go.exe`, `zig.exe`, `npm.exe`, …) are a small
launcher built alongside zvk, each with a `.shim` file naming the real
executable — real executables, so tools that start them without a shell (Node's
`spawn`) work, and Ctrl-C does not ask "Terminate batch job?". Re-run the
installer (or `zvk self-update`) to convert the `.cmd` entries of older installs.

### Mainland China

Set `ZVK_MIRROR=cn` and fetch the installer from jsDelivr:

```sh
curl -fsSL https://cdn.jsdelivr.net/gh/zoptia/zvk@main/install.sh | ZVK_MIRROR=cn sh
```

```powershell
$env:ZVK_MIRROR='cn'; irm https://cdn.jsdelivr.net/gh/zoptia/zvk@main/install.ps1 | iex
```

`ZVK_MIRROR=cn` uses golang.google.cn for Go, goproxy.cn and
sum.golang.google.cn for modules (unless you already set `GOPROXY`/`GOSUMDB`,
including with `go env -w`), a mainland Zig mirror before the community ones,
and npmmirror for Node. Verification is unchanged: Go archives must match the
index sha256, Zig archives also Zig's signature, and modules the checksum
database. Add `export ZVK_MIRROR=cn` to your shell profile so later `zvk`
commands (updates, `self-update`) keep using these sources.

Each source can also be set on its own: `GOPROXY`, `ZVK_GO_SITE`,
`ZVK_GO_MIRROR`, `ZVK_ZIG_MIRROR`, `ZVK_NODE_MIRROR`, `ZVK_NODE_DIST` (see
[Environment variables](#environment-variables)).

## Update

Updating zvk is just **re-running the installer**, and `self-update` is a
convenience that does exactly that. It takes `install.sh`/`install.ps1` from the
release it installs, downloaded with `go mod download` (so through `GOPROXY` and
checked against the checksum database), falling back to GitHub. Keeping the
real logic in one place means there is a single update path that cannot drift
from the install path.

```sh
zvk self-update                 # re-run the installer for the latest release
zvk self-update --version=v0.2.0
zvk self-update --dry-run       # show what it would do

# equivalently, just re-run the installer:
curl -fsSL https://raw.githubusercontent.com/zoptia/zvk/main/install.sh | sh
```

## Commands

```
zvk zig install [release|nightly]
zvk zig update  [release|nightly|all]
zvk zig use <channel> <version>
zvk zig uninstall <version>
zvk zig list
zvk zig which [channel]
zvk zig status [--json]

zvk go install [<version>|latest]
zvk go update
zvk go use <version>
zvk go uninstall <version>
zvk go list [--remote]
zvk go which
zvk go status [--json]

zvk node install [lts|current|<version>]
zvk node update
zvk node use <version>
zvk node uninstall <version>
zvk node list [--remote]
zvk node which
zvk node status [--json]

zvk app list
zvk app install <homebrew|claude-code|winget|scoop>
zvk app uninstall <name>

zvk ssh keygen [--name N] [--comment C] [--force]
zvk ssh list
zvk ssh show <name> [--private]
zvk ssh remove <name>
zvk ssh add <name>            # invoke ssh-add to load into ssh-agent
zvk ssh copy <name>           # copy the public key to the system clipboard
zvk ssh path [<name>]

zvk status [--json]
zvk self-install
zvk self-update [--dry-run] [--version=<v>]
zvk version
zvk help
```

## On-disk layout

```
~/.zvk/
├── bin/
│   ├── zvk                              # the manager itself
│   ├── zig          → ../zig/channels/release/zig
│   ├── zig-nightly  → ../zig/channels/nightly/zig
│   ├── go           → ../go/channels/stable/bin/go
│   ├── gofmt        → ../go/channels/stable/bin/gofmt
│   ├── node         → ../node/channels/default/bin/node
│   ├── npm          → ../node/channels/default/bin/npm
│   └── npx          → ../node/channels/default/bin/npx
├── zig/
│   ├── channels/{release,nightly}          # → ../versions/<ver>
│   └── versions/<ver>/
├── go/
│   ├── channels/stable                     # → ../versions/<ver>
│   └── versions/<ver>/                     # top level is the unpacked go/ contents
├── node/
│   ├── channels/default                    # → ../versions/<ver>
│   └── versions/<ver>/
└── ssh/
    └── keys/
        ├── id_ed25519_xxxxxxxx
        └── id_ed25519_xxxxxxxx.pub
```

## How it works

### Zig

1. Fetch <https://ziglang.org/download/index.json> for the latest version,
   tarball URL, and sha256.
2. Skip if already installed.
3. Otherwise download → verify sha256 → fetch `.minisig` and verify with the
   official Zig Ed25519 public key (using `crypto/ed25519` +
   `golang.org/x/crypto/blake2b`) → extract in pure Go
   (`github.com/ulikunitz/xz` + stdlib `archive/tar`) into
   `~/.zvk/zig/versions/<ver>/`.
   As the Zig project asks, the archive comes from a few randomly picked
   [community mirrors](https://ziglang.org/download/community-mirrors/) first,
   then ziglang.org; a mirror that fails or serves a file failing either check
   is skipped.
4. Maintain the channel symlink and the bin symlink.
5. After a nightly install, remove older nightly builds (`0.X.Y-dev.…`): only
   the newest is kept. Tagged releases and any version a channel still points
   at are never removed.
6. Generate **assistant reference docs** for that build (see below).

#### Assistant reference docs (Zig only)

Zig has no stability promise — stdlib and the build system are reorganized
across releases — and an AI assistant's training data lags the current compiler,
so it tends to write outdated Zig. After installing or switching Zig, zvk
lays out what an assistant needs to target *this* build instead of stale memory
(no LLM is involved — zvk only stages inputs). It is designed around context
cost: only a few lines are always loaded, and everything else is searched on
demand.

- `~/.zvk/CLAUDE.md` — always loaded (`@import`ed into `~/.claude/CLAUDE.md`):
  which command is which Zig series, when to use `zig-nightly`, and where the
  reference is. It names series ("0.17", "0.18-dev"), not exact builds, so daily
  nightly updates leave it unchanged and Claude Code's prompt cache keeps hitting.
- `zig/REFERENCE.<channel>.md` — a short search-first guide for that build:
  where the std source, index, language reference and release notes are, and
  how to grep them instead of reading them whole.
- `zig/versions/<ver>/STD_INDEX.md` — one `File.zig: pub decls` line per
  top-level `lib/std` file, so a grep hit says where a symbol lives.
- `zig/versions/<ver>/LANGREF.md`, `release-notes.md` — the language reference
  and the official breaking-change list, converted from HTML to Markdown
  (~450 KB and ~90 KB instead of ~1 MB and ~200 KB) so `grep '^#'` gives an
  outline and one section can be read at a time.
- `zig/ADAPTATION.<series>.md` — a cheat sheet of "what my memory gets wrong
  about this version", written by Claude once per series by following
  `zig/versions/<ver>/ADAPTATION.prompt.md`. Later sessions read it instead of
  the sources; it survives nightly updates.

`zvk self-install` also installs Claude Code skills for the situational
commands: `~/.claude/skills/zvk-fetch/` and `~/.claude/skills/zvk-serve/`. Unlike
a `CLAUDE.md` import, a skill only keeps its one-line description in context
and loads the rest when Claude needs it. zvk never overwrites a same-named
skill it did not generate.

Disable with `ZVK_NO_DOCS` (skip entirely) or `ZVK_NO_CLAUDE_MD` (keep the docs
but don't write anything into `~/.claude`).

### Go

1. Fetch <https://go.dev/dl/?mode=json> for the version list and sha256.
2. Skip if already installed.
3. Otherwise download the `.tar.gz` → verify sha256 → extract in pure Go
   (stdlib `compress/gzip` + `archive/tar`, stripping the top-level `go/`
   directory).
4. Maintain `go/channels/stable` and the `bin/{go,gofmt}` symlinks.

### Node.js

1. Fetch <https://nodejs.org/dist/index.json> and resolve the version: `lts`
   picks the newest LTS release, `current` the newest overall, or an exact
   version like `v20.11.0`.
2. Skip if already installed.
3. Otherwise fetch that release's `SHASUMS256.txt`, look up the sha256 for this
   platform's archive, download → verify sha256 → extract in pure Go
   (`.tar.gz` on POSIX, `.zip` on Windows). `ZVK_NODE_MIRROR` serves the
   release index and archives from a mirror with the same layout, but
   `SHASUMS256.txt` still comes from nodejs.org (a few KB): an archive that
   does not match is skipped for nodejs.org's own. Where nodejs.org is
   unreachable, `ZVK_NODE_DIST` replaces it entirely — and is then trusted.
4. Maintain `node/channels/default` and the `bin/{node,npm,npx}` symlinks.
   Node has a single active pointer (the commands `node`/`npm`/`npx` can't be
   suffixed per channel the way `zig`/`zig-nightly` are), so `lts`/`current`
   are install-time selectors, not persistent channels.

### Apps

Some tools aren't version-managed toolchains — Homebrew is a package manager,
Claude Code is an app, scoop is a Windows package manager; none has channels or
versions to switch between. `zvk app` installs these via their **official
scripts** (not the tarball pipeline). It is deliberately *not* a package
manager — no version tracking, no bookkeeping.

- `zvk app list` — show the apps installable **on this platform** and whether
  each is on PATH (macOS/Linux → homebrew, claude-code; Windows → winget, scoop).
- `zvk app install <name>` — run the tool's official installer (Homebrew's
  `install.sh` non-interactively; Claude Code's `install.sh`; scoop's
  `iwr | iex`). No-op if already installed. Some apps have no install script
  (winget ships with Windows' App Installer) — those just print where to get it.
  For Claude Code, zvk also turns off the in-session "How is Claude doing?"
  survey by adding `CLAUDE_CODE_DISABLE_FEEDBACK_SURVEY=1` to the `env` block of
  `~/.claude/settings.json`, even when Claude Code was already installed. Only
  that key is added; the rest of the file is kept as is, and a value you set
  yourself is never overridden. `zvk self-install` does the same when it finds
  Claude Code. `ZVK_NO_CLAUDE_MD=1` skips it.
- `zvk app uninstall <name>` — prints the official removal steps; zvk never
  deletes a system tool it didn't lay out itself.

Adding an app is one recipe in `cmd_app.go`.

#### `zvk app vminit`

Configures **this host** as a low-footprint VM node (not an install — it
reconfigures the local machine). Works on Linux and macOS:

- hostname → `vm-<primary-ipv4>` (e.g. `vm-192-168-1-50`; the primary IPv4 is
  found via the default-route interface, dots become dashes);
- disable sleep/suspend/hibernate;
- disable file indexing (Spotlight on macOS, mlocate/plocate on Linux);
- disable the graphical UI (Linux `multi-user.target`) / reduce animations (macOS).

Changes are system-level and run via `sudo` (password prompt passed through).
`zvk app vminit --dry-run` prints the exact commands without running them — run
that first to see what will change.

### SSH

1. `keygen` calls `crypto/ed25519.GenerateKey` to produce a keypair.
2. `golang.org/x/crypto/ssh`'s `MarshalAuthorizedKey` and `MarshalPrivateKey`
   emit the standard OpenSSH public key line and `openssh-key-v1` private key
   (unencrypted).
3. The private key is written with 0600 permissions.
4. `add` invokes `ssh-add`; `copy` invokes `pbcopy` on macOS, `wl-copy` or
   `xclip` on Linux.

### Browser fingerprints

`zvk fetch` is a separate helper binary, `zvk-fetch`: its TLS libraries are
about three quarters of zvk's dependency source, so they are not part of the
regular install. The first `zvk fetch` builds it (about a minute) at the same
version as zvk, and it is rebuilt automatically after zvk is updated.

`zvk fetch` follows the default Chrome profile in its linked `tls-client` release.
With `tls-client v1.18.1`, that default is Chrome 150; Chrome 152 and 154 are also available
as explicit profiles. Existing binaries do not update profiles at runtime.

```sh
zvk fetch --list-profiles
zvk fetch https://example.com
zvk fetch --profile chrome_154 https://example.com
zvk fetch --profile chrome_154_PSK https://example.com
```

Chrome User-Agent and Client Hints versions derive from the selected profile,
including PSK variants. Client Hints brand ordering and GREASE values follow
[Chromium's version-seeded generation](https://chromium.googlesource.com/chromium/src/+/main/components/embedder_support/user_agent_utils.cc).
Profile names are case-insensitive. Non-Chrome profiles select the transport
fingerprint while retaining the default Chrome headers; use `-A` and `-H` to
customize those headers. Browser fingerprints can improve compatibility with
some sites but do not execute JavaScript or guarantee access.

## Reliability and file receiving

Toolchain install/use/uninstall operations use a per-toolchain OS lock. A second
concurrent mutation fails with an actionable error; locks are released when the
process exits, including crashes. Downloads are extracted into private staging
directories and required files are checked before publishing a version. Failed
extraction leaves existing installations and channel mappings unchanged. Channel
and command-entry updates are preflighted and rolled back on write errors.
Windows updates multiple command-entry files, so the group is not crash-atomic.

Archive operations are confined to the extraction directory, including symlink
traversal. Version and SSH key names must be portable single path components.

```sh
zvk serve --receive ./inbox/ --once
zvk serve --receive result.bin --max-bytes 104857600
```

Directory uploads preserve existing files and select a unique name on collision,
including concurrent requests. Publishing uses hard links and requires a filesystem
that supports them. Single-file uploads intentionally replace the destination only
after the complete body has been received. Interrupted and oversized uploads leave
no partial destination. The upload limit defaults to 1 GiB; `--max-bytes 0` disables
it. There is no total transfer deadline (a large upload over a slow link can take
long), but an upload that stops sending for 60 seconds is cut off. Upload names
starting with `.` are replaced by a generated name, so a client cannot create
dotfiles such as `.bash_profile`. In receive mode,
`--once` admits one upload at a time, permits retry after failure, and exits after
the first successful save and response shutdown. Other methods return HTTP 405.

Every `zvk serve` URL, in both directions, starts with a random 120-bit access
token (`http://<host>:8000/<token>/report.html`); requests without it get a 404.
The server listens on the LAN by default, and even on localhost any web page
you visit could otherwise POST to a receive server. `--no-token` turns this off.

When serving a directory, dotfiles and dot-directories (`.git`, `.env`, `.ssh`)
are neither served nor listed, and symlinks pointing outside the directory are
not followed. `--once` applies to a single file only (it exits after the first
complete download; range requests don't count).

### Checks

```sh
go test -race ./...
go vet ./...
go build -o zvk .
```

Tests use temporary directories and synthetic archives, without installing real
toolchains or changing shell configuration.

## Environment variables

| Variable                | Effect                                                  |
|-------------------------|---------------------------------------------------------|
| `ZVK_ROOT`           | Install root (defaults to `~/.zvk`)                  |
| `ZVK_NO_MODIFY_PATH` | Skip adding bin to PATH (shell rc, or the Windows user PATH) |
| `ZVK_NO_MINISIGN`    | Skip minisign verification of Zig tarballs (not advised) |
| `ZVK_NO_DOCS`        | Skip generating the Zig assistant reference docs        |
| `ZVK_NO_CLAUDE_MD`   | Generate the docs but don't write into `~/.claude` (no `CLAUDE.md` import, no skills, no `settings.json` defaults) |
| `ZVK_VERSION`        | Module version the installer builds (`self-update` forwards it) |
| `ZVK_MIRROR`         | Regional source preset; `cn` fills in the variables below that are unset (see [Mainland China](#mainland-china)) |
| `GOPROXY`, `GOSUMDB` | Go module proxy and checksum database used by the installer, `self-update` and the `zvk-fetch` build |
| `ZVK_GO_SITE`        | Go version/index site (default `https://go.dev`) |
| `ZVK_GO_MIRROR`      | Flat directory of Go archives (e.g. `https://dl.google.com/go/`); verified against the index sha256 |
| `ZVK_ZIG_MIRROR`     | Comma-separated Zig mirror base URLs tried in order before ziglang.org; `community` = random community mirrors (the default), `off` = ziglang.org only. Archives are verified by sha256 and minisign |
| `ZVK_NODE_MIRROR`    | Node.js distribution mirror (e.g. `https://cdn.npmmirror.com/binaries/node`) for the release index and archives; archives are verified against nodejs.org's `SHASUMS256.txt` |
| `ZVK_NODE_DIST`      | Replaces nodejs.org itself (index, checksums, archives), for networks that cannot reach it; trusted |

## Build from source

Requires Go 1.27 or newer.

```sh
go install github.com/zoptia/zvk@latest    # straight to $GOBIN
# or, from a clone:
git clone https://github.com/zoptia/zvk
cd zvk
go build -o zvk .
./zvk self-install
zvk zig install
zvk go install
```

## Third-party dependencies

Direct dependencies:

- `golang.org/x/crypto` — SSH key serialization and BLAKE2b for minisign.
- `golang.org/x/sys` — Windows process locking.
- `golang.org/x/net` — HTML parsing, to convert Zig's docs to Markdown.
- `github.com/ulikunitz/xz` — pure-Go xz decompression (Zig ships only
  `.tar.xz` for macOS and Linux).

Only `zvk-fetch` (built on first use of `zvk fetch`) also uses
`github.com/bogdanfinn/tls-client` and `github.com/bogdanfinn/fhttp` for browser
TLS/HTTP2 fingerprints. Installing zvk itself never downloads them.

tar/gz/zip are handled entirely by the standard library (`archive/tar`,
`compress/gzip`, `archive/zip`); there is no dependency on the system `tar`
binary, so zvk runs in minimal environments where `tar` is absent.

## License

[Apache-2.0](LICENSE)
