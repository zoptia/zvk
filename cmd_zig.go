package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	zigIndexURL = "https://ziglang.org/download/index.json"

	// The Zig project asks tools to download from community mirrors rather than
	// ziglang.org, which is a single small server. Mirrors serve every release
	// and nightly tarball (and its .minisig) flat under the mirror URL; they are
	// untrusted, since each archive must match the index sha256 and Zig's
	// minisign signature. See https://ziglang.org/download/community-mirrors/.
	zigMirrorListURL = "https://ziglang.org/download/community-mirrors.txt"

	// zigMirrorTries caps how many community mirrors are tried before falling
	// back to ziglang.org, so a run of dead mirrors costs bounded time.
	zigMirrorTries = 3

	// Zig project's official minisign public key. Source: https://ziglang.org/download/
	zigMinisignPubkey = "RWSGOq2NVecA2UPNdBUZykf1CCb147pkmdtYxgb3Ti+JO/wCYvhbAb/U"

	zigDefaultChannel = "release"
)

const zigUsage = `Usage:
  zvk zig install [release|nightly]    Install Zig (default: release)
  zvk zig update  [release|nightly|all] Re-run install for the given target(s)
  zvk zig use <channel> <version>      Point a channel at an installed version
  zvk zig uninstall <version>          Remove an installed version
  zvk zig list                         List installed versions and channel state
  zvk zig which [channel]              Show active version for a channel
  zvk zig status [--json]              Print state (text or JSON)
`

// zigDirs is the zig on-disk layout. It's a standalone var (not zigTC.dirs) so
// zigdoc.go can use it without forming an initialization cycle through
// zigTC.postInstall = writeZigDocs.
var zigDirs = toolDirs{name: "zig"}

// zigTC is the Zig driver. Release picks the latest semver from the index;
// nightly tracks `master` and keeps only the newest build on disk. Tarballs are verified by sha256 then minisign.
var zigTC = &toolchain{
	name:           "zig",
	usage:          zigUsage,
	defaultChannel: zigDefaultChannel,
	archiveStrip:   1,
	dirs:           zigDirs,
	channels: []channelInfo{
		{name: "release", label: "(release, default)"},
		{name: "nightly", label: "(nightly, opt-in)"},
	},
	isInstalled: func(versionDir string) bool {
		return fileExists(filepath.Join(versionDir, zigExeName())) &&
			fileExists(filepath.Join(versionDir, "lib", "std", "std.zig"))
	},
	// bin/zig for release, bin/zig-nightly for nightly; the executable sits at
	// the version-dir root (lib/ is adjacent, so Zig finds it via the symlink).
	bins: func(channel string) []binSpec {
		link := "zig"
		if channel == "nightly" {
			link = "zig-nightly"
		}
		return []binSpec{{link: link, exe: zigExeName}}
	},
	parseInstall: func(args []string) (string, string, error) {
		channel := zigDefaultChannel
		for _, a := range args {
			if strings.HasPrefix(a, "--") {
				return "", "", usageErrorf("zig: unknown flag '%s'", a)
			}
			channel = a
		}
		return channel, "latest", nil
	},
	parseUse: func(args []string) (string, string, error) {
		if len(args) < 2 {
			return "", "", usageErrorf("usage: zvk zig use <channel> <version>")
		}
		return args[0], args[1], nil
	},
	resolve:     resolveZigAsset,
	postInstall: writeZigDocs,
	// Nightly builds ("0.X.Y-dev.N+HASH") are large and superseded daily, so only
	// the newest is kept; tagged releases are never pruned.
	rolling: func(version string) bool { return strings.Contains(version, "-dev") },
}

func zigExeName() string {
	if isWindows() {
		return "zig.exe"
	}
	return "zig"
}

// resolveZigAsset fetches the Zig index and builds the download for a channel.
// The `requested` arg is ignored — Zig channels always resolve to their newest
// (latest release semver, or `master` for nightly).
func resolveZigAsset(channel, _ string) (toolAsset, error) {
	target, err := currentTarget()
	if err != nil {
		return toolAsset{}, err
	}
	indexBytes, err := downloadToMemory(zigIndexURL)
	if err != nil {
		return toolAsset{}, err
	}
	entry, err := resolveZigEntry(indexBytes, channel, target)
	if err != nil {
		return toolAsset{}, err
	}
	tarballURL := entry.Tarball
	filename := path.Base(tarballURL)
	return toolAsset{
		version:  entry.Version,
		url:      tarballURL,
		sha256:   entry.Shasum,
		filename: filename,
		mirrors:  zigMirrorURLs(filename),
		verify: func(tarball []byte, src string, w io.Writer) error {
			if os.Getenv("ZVK_NO_MINISIGN") != "" {
				fmt.Fprintln(w, "[zvk zig] minisign verification skipped (ZVK_NO_MINISIGN set)")
				return nil
			}
			sigURL := minisigURL(src)
			fmt.Fprintf(w, "[zvk zig] fetching %s\n", sigURL)
			sig, err := downloadToMemory(sigURL)
			if err != nil {
				return err
			}
			// The signed file name binds the signature to this exact archive,
			// whichever source served it.
			if err := verifyMinisign(tarball, sig, zigMinisignPubkey, filename); err != nil {
				return fmt.Errorf("minisign verification failed: %w", err)
			}
			fmt.Fprintln(w, "[zvk zig] minisign verified")
			return nil
		},
	}, nil
}

// ============================================================================
// Index parsing
// ============================================================================

type zigEntry struct {
	Version string
	Tarball string
	Shasum  string
}

// resolveZigEntry picks the tarball entry for `channel` + `target` from the
// release index. For `release`, the latest semver key (excluding `master`) wins.
func resolveZigEntry(indexJSON []byte, channel, target string) (zigEntry, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(indexJSON, &raw); err != nil {
		return zigEntry{}, err
	}

	var key string
	switch channel {
	case "nightly":
		key = "master"
	case "release":
		key = pickLatestRelease(raw)
		if key == "" {
			return zigEntry{}, fmt.Errorf("no release found in index")
		}
	default:
		return zigEntry{}, fmt.Errorf("unknown channel: %s", channel)
	}

	chRaw, ok := raw[key]
	if !ok {
		return zigEntry{}, fmt.Errorf("channel key %q not found", key)
	}
	var ch map[string]json.RawMessage
	if err := json.Unmarshal(chRaw, &ch); err != nil {
		return zigEntry{}, err
	}

	version := key
	if v, ok := ch["version"]; ok {
		_ = json.Unmarshal(v, &version)
	}

	tRaw, ok := ch[target]
	if !ok {
		return zigEntry{}, fmt.Errorf("unsupported target %q (channel %q)", target, channel)
	}
	var t struct {
		Tarball string `json:"tarball"`
		Shasum  string `json:"shasum"`
	}
	if err := json.Unmarshal(tRaw, &t); err != nil {
		return zigEntry{}, err
	}
	if t.Tarball == "" || t.Shasum == "" {
		return zigEntry{}, fmt.Errorf("missing tarball/shasum for %s/%s", channel, target)
	}
	return zigEntry{Version: version, Tarball: t.Tarball, Shasum: t.Shasum}, nil
}

func pickLatestRelease(m map[string]json.RawMessage) string {
	var best string
	var bestParts [3]int
	for k := range m {
		if k == "master" {
			continue
		}
		p, ok := parseSemver3(k)
		if !ok {
			continue
		}
		if best == "" || semverGreater(p, bestParts) {
			best = k
			bestParts = p
		}
	}
	return best
}

func parseSemver3(s string) ([3]int, bool) {
	var p [3]int
	parts := strings.SplitN(s, ".", 4)
	if len(parts) < 3 {
		return p, false
	}
	for i := 0; i < 3; i++ {
		v, err := strconv.Atoi(parts[i])
		if err != nil {
			return p, false
		}
		p[i] = v
	}
	return p, true
}

func semverGreater(a, b [3]int) bool {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// zigMirrorURLs returns the mirror download URLs to try for filename, before
// ziglang.org itself. ZVK_ZIG_MIRROR (comma-separated base URLs, in order;
// "community" expands to random community mirrors) replaces the default; "off"
// disables mirrors. The default is a few random community mirrors, which
// spreads load as the Zig project asks.
func zigMirrorURLs(filename string) []string {
	var bases []string
	switch v := strings.TrimSpace(os.Getenv("ZVK_ZIG_MIRROR")); v {
	case "off", "none":
		return nil
	case "":
		bases = communityZigMirrors()
	default:
		// "community" in the list stands for a few random community mirrors.
		for _, item := range strings.Split(v, ",") {
			if strings.TrimSpace(item) == "community" {
				bases = append(bases, communityZigMirrors()...)
			} else {
				bases = append(bases, parseMirrorList(item)...)
			}
		}
	}
	urls := make([]string, 0, len(bases))
	for _, b := range bases {
		urls = append(urls, b+"/"+url.PathEscape(filename)+"?source=zvk")
	}
	return urls
}

// parseMirrorList extracts https base URLs, one per line, without a trailing
// slash. Anything else (comments, blank lines, plain http) is ignored.
func parseMirrorList(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(strings.TrimSpace(line), "/")
		if u, err := url.Parse(line); err == nil && u.Scheme == "https" && u.Host != "" && u.RawQuery == "" {
			out = append(out, line)
		}
	}
	return out
}

// minisigURL is the signature URL for an archive URL: ".minisig" appended to
// the path, keeping any query (a mirror's ?source=zvk).
func minisigURL(archiveURL string) string {
	u, err := url.Parse(archiveURL)
	if err != nil {
		return archiveURL + ".minisig"
	}
	u.Path += ".minisig"
	u.RawPath = ""
	return u.String()
}

// communityZigMirrors returns up to zigMirrorTries community mirrors in random
// order. A failure to fetch the list just means no mirrors.
func communityZigMirrors() []string {
	list, err := downloadToMemory(zigMirrorListURL)
	if err != nil {
		return nil
	}
	bases := parseMirrorList(string(list))
	rand.Shuffle(len(bases), func(i, j int) { bases[i], bases[j] = bases[j], bases[i] })
	return bases[:min(len(bases), zigMirrorTries)]
}
