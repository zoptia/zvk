package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
)

// ============================================================================
// fetch — launcher for the separate zvk-fetch binary.
//
// The implementation (internal/fetch, cmd/zvk-fetch) depends on tls-client and
// its utls/quic/brotli/compress forks: ~150 MB and ~2,700 files of module
// source, several times the rest of zvk. Those used to be downloaded and
// compiled on every install, which on Windows (antivirus scanning each new
// file) was a large share of install time, for a command most users never run.
//
// Because zvk-fetch is a different package of the same module, `go install
// github.com/zoptia/zvk@v` never fetches those modules. The first `zvk fetch`
// builds github.com/zoptia/zvk/cmd/zvk-fetch at exactly the version of the
// running zvk into <root>/bin, records that version, and rebuilds when zvk
// changes version.
// ============================================================================

const fetchPackage = modulePath + "/cmd/zvk-fetch"

func runFetch(args []string, stdout io.Writer) error {
	root, err := defaultRoot()
	if err != nil {
		return err
	}
	exe, err := ensureFetchBinary(root, os.Stderr)
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.ExitCode()) // zvk-fetch already printed its error
		}
		return err
	}
	return nil
}

// ensureFetchBinary returns the path of an up-to-date zvk-fetch, building it
// first if it is missing or was built for another zvk version.
func ensureFetchBinary(root string, log io.Writer) (string, error) {
	bin := binDir(root)
	exe := filepath.Join(bin, "zvk-fetch"+exeSuffix())
	stamp := filepath.Join(bin, ".zvk-fetch.version")
	version := fetchBuildVersion()
	if have, err := os.ReadFile(stamp); err == nil && strings.TrimSpace(string(have)) == version && fileExists(exe) {
		return exe, nil
	}

	goExe, err := findGo(root)
	if err != nil {
		return "", fmt.Errorf("fetch: building zvk-fetch needs Go: %w (run: zvk go install)", err)
	}
	fmt.Fprintf(log, "[zvk fetch] first use: building %s@%s (one-time, about a minute)\n", fetchPackage, version)
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return "", err
	}
	cmd := exec.Command(goExe, "install", "-ldflags=-s -w", fetchPackage+"@"+version)
	cmd.Env = append(os.Environ(), "GOBIN="+bin)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("fetch: go install %s@%s: %w", fetchPackage, version, err)
	}
	if err := writeFileAtomic(stamp, []byte(version+"\n"), 0o644); err != nil {
		return "", err
	}
	return exe, nil
}

// fetchBuildVersion is the module version zvk-fetch is built at: the version
// this zvk binary was itself installed at (a tag, or a pseudo-version for a
// commit), so the pair always comes from the same source. A local `go build`
// reports "(devel)"; it falls back to the tag matching zvkVersion, and
// ZVK_VERSION overrides both.
func fetchBuildVersion() string {
	if v := strings.TrimSpace(os.Getenv("ZVK_VERSION")); v != "" && v != "latest" {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Path == modulePath &&
		info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "v" + zvkVersion
}

// findGo locates a go command: the zvk-managed stable Go first (the one that
// built zvk), then any go on PATH.
func findGo(root string) (string, error) {
	if ver, err := goTC.dirs.readActive(root, goChannel); err == nil && ver != "" {
		exe := filepath.Join(goTC.dirs.versionDir(root, ver), "bin", goExeName())
		if fileExists(exe) {
			return exe, nil
		}
	}
	return exec.LookPath("go")
}

func exeSuffix() string {
	if isWindows() {
		return ".exe"
	}
	return ""
}
