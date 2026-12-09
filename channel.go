package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// toolDirs is the `<root>/<name>/{channels,versions}/...` layout shared by every
// managed toolchain. zig and go each instantiate one; everything tool-specific
// (bin shim layout, archive shape, channel set) stays in the cmd_*.go file.
type toolDirs struct{ name string }

func (d toolDirs) channelsDir(root string) string {
	return filepath.Join(root, d.name, "channels")
}

func (d toolDirs) versionsDir(root string) string {
	return filepath.Join(root, d.name, "versions")
}

func (d toolDirs) versionDir(root, version string) string {
	return filepath.Join(root, d.name, "versions", version)
}

func (d toolDirs) readActive(root, channel string) (string, error) {
	return readActiveVersion(d.channelsDir(root), channel)
}

func (d toolDirs) setActive(root, channel, version string) error {
	return setActiveVersion(d.channelsDir(root), channel, version)
}

// readActiveVersion returns the version a channel currently points at, or "" if unset.
// POSIX uses a directory symlink under `channelsDir/<channel>`; Windows uses
// `channelsDir/<channel>.txt` to avoid needing the symlink privilege.
func readActiveVersion(channelsDir, channel string) (string, error) {
	if err := validateName("channel", channel); err != nil {
		return "", err
	}
	if isWindows() {
		path := filepath.Join(channelsDir, channel+".txt")
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return "", nil
			}
			return "", err
		}
		version := trimNewlines(string(data))
		if err := validateName("version", version); err != nil {
			return "", err
		}
		return version, nil
	}
	link := filepath.Join(channelsDir, channel)
	target, err := os.Readlink(link)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	version := filepath.Base(target)
	if target != filepath.Join("..", "versions", version) {
		return "", fmt.Errorf("invalid channel target: %q", target)
	}
	if err := validateName("version", version); err != nil {
		return "", err
	}
	return version, nil
}

// setActiveVersion records `version` as the active version for `channel`.
// Callers must ensure `versions/<version>/` already exists alongside.
func setActiveVersion(channelsDir, channel, version string) error {
	if err := validateName("channel", channel); err != nil {
		return err
	}
	if err := validateName("version", version); err != nil {
		return err
	}
	if err := os.MkdirAll(channelsDir, 0o755); err != nil {
		return err
	}
	if isWindows() {
		path := filepath.Join(channelsDir, channel+".txt")
		return writeFileAtomic(path, []byte(version), 0o644)
	}
	link := filepath.Join(channelsDir, channel)
	// `channels/<ch>` -> `../versions/<ver>` (a sibling under the same tool root).
	target := filepath.Join("..", "versions", version)
	return replaceSymlink(target, link)
}

// shimLauncherName is the launcher the installer builds into bin/ on Windows
// (cmd/zvk-shim); zvk copies it to bin/<tool>.exe.
const shimLauncherName = "zvk-shim.exe"

// windowsBinFiles lists every file a Windows bin entry may consist of: the
// launcher copy, its .shim target file, and the legacy .cmd wrapper.
func windowsBinFiles(bd, link string) []string {
	base := filepath.Join(bd, link)
	return []string{base + ".exe", base + ".shim", base + ".cmd"}
}

// writeWindowsBin points bin/<link> at argv (an executable and the arguments
// to put before the user's). Unprivileged Windows users can't create symlinks,
// so the entry is a copy of the zvk-shim launcher plus a <link>.shim file
// naming the target; switching versions rewrites only the .shim file, never a
// possibly running .exe, and the .exe is rewritten only when the launcher
// itself changed (and left as is if that fails because it is running). Without a launcher (zvk installed by plain `go install`) an
// existing entry is retargeted, or a .cmd wrapper is written as a fallback.
func writeWindowsBin(bd, link string, launcher []byte, argv []string) error {
	files := windowsBinFiles(bd, link)
	exe, shim, cmd := files[0], files[1], files[2]
	if launcher == nil && !fileExists(exe) {
		return writeFileAtomic(cmd, cmdWrapper(argv), 0o644)
	}
	if launcher != nil {
		// Windows cannot replace a running executable. An existing (older)
		// launcher reads the same .shim format, so it is kept until next time.
		if _, err := writeFileIfChanged(exe, launcher, 0o755); err != nil && !fileExists(exe) {
			return err
		}
	}
	if err := writeFileAtomic(shim, shimFile(argv), 0o644); err != nil {
		return err
	}
	if err := os.Remove(cmd); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// shimFile is the .shim format cmd/zvk-shim reads: one argv element per line.
func shimFile(argv []string) []byte {
	return []byte(strings.Join(argv, "\r\n") + "\r\n")
}

// cmdWrapper is the fallback .cmd entry: argv quoted, the user's args appended.
func cmdWrapper(argv []string) []byte {
	var b strings.Builder
	b.WriteString("@")
	for _, a := range argv {
		fmt.Fprintf(&b, "\"%s\" ", a)
	}
	b.WriteString("%*\r\n")
	return []byte(b.String())
}
