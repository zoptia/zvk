package main

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// ============================================================================
// Download sources by region.
//
// Each upstream has its own override (ZVK_GO_SITE, ZVK_GO_MIRROR,
// ZVK_NODE_MIRROR, ZVK_ZIG_MIRROR, GOPROXY, GOSUMDB). ZVK_MIRROR=cn is a preset
// that fills in mainland-China sources for whichever of them the user has not
// set, so one variable is enough. It is explicit rather than guessed from IP or
// timezone: a wrong guess would be slow and hard to diagnose.
//
// The presets never weaken verification. Go archives are checked against the
// index sha256, Zig archives against the index sha256 and Zig's minisign key,
// and modules against the checksum database (sum.golang.google.cn serves the
// same signed tree as sum.golang.org). Node is the exception: SHASUMS256.txt
// comes from the same mirror as the archive, so ZVK_NODE_MIRROR is trusted.
// ============================================================================

var mirrorPresets = map[string]map[string]string{
	"cn": {
		"ZVK_GO_SITE":     "https://golang.google.cn",
		"ZVK_NODE_MIRROR": "https://cdn.npmmirror.com/binaries/node",
		// A mainland mirror first, then the usual random community mirrors.
		"ZVK_ZIG_MIRROR": "https://fs.liujiacai.net/zigbuilds,community",
		"GOPROXY":        "https://goproxy.cn,direct",
		"GOSUMDB":        "sum.golang.google.cn",
	},
}

// applyMirrorPreset sets the preset's variables that are not already set. A
// GOPROXY/GOSUMDB the user configured with `go env -w` also counts as set: an
// environment variable would silently override it.
func applyMirrorPreset() {
	preset := mirrorPresets[strings.ToLower(strings.TrimSpace(os.Getenv("ZVK_MIRROR")))]
	for k, v := range preset {
		if os.Getenv(k) != "" || (strings.HasPrefix(k, "GO") && goEnvFileSets(k)) {
			continue
		}
		os.Setenv(k, v)
	}
}

// goEnvFileSets reports whether the Go environment file (`go env -w`) sets key.
func goEnvFileSets(key string) bool {
	path := os.Getenv("GOENV")
	if path == "off" {
		return false
	}
	if path == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return false
		}
		path = filepath.Join(dir, "go", "env")
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), "="); ok && strings.TrimSpace(k) == key && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}
