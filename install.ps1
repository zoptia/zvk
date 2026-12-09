# zvk installer (Windows): download a Go toolchain that zvk manages itself, build
# & install zvk from source with it via `go install`, then wire up PATH and pull
# a Zig toolchain. The compiled binary carries no Mark-of-the-Web, so it avoids
# the usual SmartScreen prompt that hits downloaded executables. Re-running this
# script repairs and upgrades an existing install (the canonical update path).
#
# Usage:
#   irm https://raw.githubusercontent.com/zoptia/zvk/main/install.ps1 | iex
#
# Env:
#   ZVK_VERSION   module version to install (default: latest)
#   ZVK_ROOT      install root (default: %USERPROFILE%\.zvk)
#   GOPROXY       Go module proxy
#   ZVK_GO_SITE   site serving the Go version/index in go.dev's layout
#                 (default: https://go.dev)
#   ZVK_GO_MIRROR flat directory of Go archives, verified against the index
#                 sha256 (e.g. https://dl.google.com/go/)
#   ZVK_MIRROR    regional preset: "cn" uses mainland-China sources for Go,
#                 modules (unless GOPROXY/GOSUMDB are already configured),
#                 Zig and Node. Verification is unchanged.

$ErrorActionPreference = 'Stop'
# Windows PowerShell 5.1 redraws the progress bar for every chunk Invoke-WebRequest
# reads, which slows a ~70 MB download by an order of magnitude or more.
$ProgressPreference = 'SilentlyContinue'

$Module  = 'github.com/zoptia/zvk'
$Version = if ($env:ZVK_VERSION) { $env:ZVK_VERSION } else { 'latest' }
$Root    = if ($env:ZVK_ROOT)    { $env:ZVK_ROOT }    else { Join-Path $HOME '.zvk' }
# GOPROXY / GOSUMDB are deliberately not defaulted here: a process value would
# override a proxy the user set with `go env -w` (e.g. goproxy.cn), and Go's
# own default is already proxy.golang.org.
$Cn       = $env:ZVK_MIRROR -eq 'cn'   # -eq is case-insensitive
$GoSite   = if ($env:ZVK_GO_SITE)   { $env:ZVK_GO_SITE.TrimEnd('/') }   elseif ($Cn) { 'https://golang.google.cn' } else { 'https://go.dev' }
$GoMirror = if ($env:ZVK_GO_MIRROR) { $env:ZVK_GO_MIRROR.TrimEnd('/') } else { "$GoSite/dl" }

# Phase timing: printed so a slow install shows where the time went.
$clock = [System.Diagnostics.Stopwatch]::StartNew()
function Write-Phase($msg) { Write-Host ("[zvk] {0} ({1:n0}s)" -f $msg, $clock.Elapsed.TotalSeconds) }

# Invoke-Native runs a native command and fails on a non-zero exit code. Native
# programs log progress to stderr (curl's bar, "go: downloading ..."); with
# $ErrorActionPreference = 'Stop', Windows PowerShell 5.1 can turn those lines
# into terminating errors when output is redirected (CI, log capture), so the
# preference is relaxed for the call and the exit code decides instead.
# Arguments are an explicit string array (not $args), so "--flag" values are
# never parsed as PowerShell parameter names on the way through.
function Invoke-Native([string]$Exe, [string[]]$Argv) {
    $saved = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try { & $Exe @Argv } finally { $ErrorActionPreference = $saved }
    if ($LASTEXITCODE -ne 0) { throw "[zvk] $(Split-Path -Leaf $Exe) $($Argv -join ' ') failed (exit $LASTEXITCODE)" }
}

# Download-File prefers the curl.exe bundled with Windows 10 1803+ (a native
# client with a progress bar and retries), falling back to Invoke-WebRequest.
function Download-File($url, $out) {
    $curl = Get-Command curl.exe -CommandType Application -ErrorAction SilentlyContinue
    if ($curl) {
        try {
            Invoke-Native $curl.Source @('--fail', '--location', '--retry', '3', '--progress-bar', '--output', $out, $url)
            return
        } catch {
            Write-Host "$_; retrying with Invoke-WebRequest"
        }
    }
    Invoke-WebRequest $url -OutFile $out
}

$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
    'ARM64' { 'arm64' }
    'AMD64' { 'amd64' }
    default { 'amd64' }
}

# zvk always manages its own Go, regardless of any system install. Download the
# latest Go straight into the managed versions dir: this same copy both builds
# zvk and becomes zvk's default `go`. A non-zvk `go` already on PATH (if any) is
# reported afterwards by `zvk go install` — zvk never touches the system copy.
$gover = ((Invoke-RestMethod "$GoSite/VERSION?m=text") -split "`n")[0].Trim()
$godir = Join-Path $Root "go\versions\$gover"

# A managed Go is only trusted if the toolchain is actually complete. If a prior
# run's download/extract was interrupted it can leave bin\go.exe present (it
# precedes src\ in the archive) but src\ incomplete, which then fails every build
# with "package ... is not in std". So validate src\ too, not just that go.exe
# exists.
function Test-GoOk($dir) {
    $exe = Join-Path $dir 'bin\go.exe'
    if (-not (Test-Path $exe)) { return $false }
    if (-not (Test-Path (Join-Path $dir 'src\runtime'))) { return $false }
    try { & $exe version *> $null } catch { return $false }
    return $LASTEXITCODE -eq 0
}

if (Test-GoOk $godir) {
    Write-Host "[zvk] managed Go $gover already present"
} else {
    Write-Host "[zvk] installing managed Go $gover into $godir"
    # Extract into a sibling dir and rename into place only once complete, so a
    # truncated download/extract never leaves a half-written $godir that the
    # check above would later mistake for a good install (the final Move-Item is
    # an atomic rename — $extract and $godir share the same volume under $Root).
    $extract = "$godir.extract"
    if (Test-Path $godir)   { Remove-Item -Recurse -Force $godir }
    if (Test-Path $extract) { Remove-Item -Recurse -Force $extract }
    $zip = Join-Path $env:TEMP "$gover.windows-$arch.zip"
    $goarchive = "$gover.windows-$arch.zip"
    # The archive is always checked against the sha256 in the index (as zvk
    # itself requires), whether it comes from the Go site or a mirror.
    $want = (Invoke-RestMethod "$GoSite/dl/?mode=json").files |
        Where-Object { $_.filename -eq $goarchive } |
        Select-Object -First 1 -ExpandProperty sha256
    if (-not $want) { throw "[zvk] no sha256 for $goarchive in $GoSite index; aborting" }
    Write-Host "[zvk] downloading $GoMirror/$goarchive"
    Download-File "$GoMirror/$goarchive" $zip
    $got = (Get-FileHash -Algorithm SHA256 $zip).Hash.ToLower()
    if ($got -ne $want) {
        Remove-Item $zip
        throw "[zvk] sha256 mismatch for $goarchive (got $got, want $want); aborting"
    }
    # Archives wrap everything in a top-level go\ — extract, validate, then lift
    # that go\ dir into place. ZipFile is used instead of Expand-Archive, which is
    # very slow on an archive with ~15k entries.
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    [System.IO.Compression.ZipFile]::ExtractToDirectory($zip, $extract)
    Remove-Item $zip
    $staged = Join-Path $extract 'go'
    if (-not (Test-GoOk $staged)) {
        Remove-Item -Recurse -Force $extract
        throw "[zvk] managed Go download looks incomplete (truncated stream?); aborting"
    }
    Move-Item $staged $godir
    Remove-Item -Recurse -Force $extract
    Write-Phase "managed Go $gover ready"
}
$goexe = Join-Path $godir 'bin\go.exe'

# ZVK_MIRROR=cn: regional module proxy and checksum database, unless the user
# already chose them (in the environment, or with `go env -w`, which `go env`
# reports). sum.golang.google.cn serves the same signed checksum tree.
if ($Cn) {
    $env:ZVK_MIRROR = 'cn'
    if ((& $goexe env GOPROXY) -eq 'https://proxy.golang.org,direct') { $env:GOPROXY = 'https://goproxy.cn,direct' }
    if ((& $goexe env GOSUMDB) -eq 'sum.golang.org') { $env:GOSUMDB = 'sum.golang.google.cn' }
    Write-Host "[zvk] ZVK_MIRROR=cn: GOPROXY=$(& $goexe env GOPROXY) GOSUMDB=$(& $goexe env GOSUMDB)"
}

# Build & install zvk into <root>\bin via GOBIN. GOTOOLCHAIN=local stops Go from
# re-downloading a toolchain just to satisfy go.mod — the managed one suffices.
$bin = Join-Path $Root 'bin'
New-Item -ItemType Directory -Force -Path $bin | Out-Null

# Drop only this module's download cache before installing. Without this, a stale
# cached @latest resolution (or an already-downloaded version) can make
# `go install ...@latest` a silent no-op right after a new tag is pushed: Go
# reuses the cache instead of re-querying the proxy, so the rebuild lands on the
# old version while still reporting success. Scoped to this module's @v subtree
# so other modules' caches stay intact. Cache files are read-only.
$modcache  = (& $goexe env GOMODCACHE).Trim()
$modverDir = Join-Path $modcache "cache\download\$Module\@v"
if ($modcache -and (Test-Path $modverDir)) {
    Write-Host "[zvk] refreshing module cache for $Module"
    Get-ChildItem -Recurse -Force $modverDir | ForEach-Object { $_.Attributes = 'Normal' }
    Remove-Item -Recurse -Force $modverDir -ErrorAction SilentlyContinue
}

Write-Host "[zvk] go install $Module@$Version"
$env:GOTOOLCHAIN = 'local'
$env:GOBIN = $bin
# -s -w drops the symbol table and DWARF: a faster link and a ~30% smaller
# binary. Panics still print function names (pclntab is kept).
# zvk-shim (same module, same version, stdlib + x/sys) is the launcher zvk
# copies to bin\<tool>.exe; without it zvk falls back to .cmd wrappers.
Invoke-Native $goexe @('install', '-ldflags=-s -w', "$Module@$Version", "$Module/cmd/zvk-shim@$Version")
Write-Phase "zvk built"

# Wire up PATH, promote the just-extracted Go to the `stable` channel, then pull
# Zig. `go use` is a purely local re-link (no index fetch, no download): it pins
# stable at exactly the version that built zvk, rather than re-resolving
# "latest" — which could have moved on and pulled a different Go.
$zvk = Join-Path $bin 'zvk.exe'
Invoke-Native $zvk @('self-install')
# self-install put $bin on the user PATH (registry) for new terminals; put it on
# this session's PATH too, so zvk, go and zig work right away (`irm | iex` runs
# in the caller's session).
if (-not $env:ZVK_NO_MODIFY_PATH -and -not (($env:Path -split ';') -contains $bin)) {
    $env:Path = "$bin;$env:Path"
}
Invoke-Native $zvk @('go', 'use', $gover)
Invoke-Native $zvk @('zig', 'install')
Write-Phase "done"
