package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// setupPath idempotently puts `binDir` on PATH: in the user's shell rc file,
// or on Windows in the user's PATH in the registry (setupWindowsPath).
// Skipped when `ZVK_NO_MODIFY_PATH` is set.
func setupPath(binDir string, stdout io.Writer) error {
	if os.Getenv("ZVK_NO_MODIFY_PATH") != "" {
		return nil
	}
	if isWindows() {
		return setupWindowsPath(binDir, stdout)
	}
	manual := "export PATH=" + shQuote(binDir) + `":$PATH"`
	if strings.ContainsAny(binDir, "\n\r") {
		fmt.Fprintf(stdout, "[zvk] %q contains a line break; not editing shell startup files\n", binDir)
		return nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}

	shell := os.Getenv("SHELL")
	if shell == "" {
		fmt.Fprintf(stdout, "[zvk] SHELL not set; add to PATH manually:\n  %s\n", manual)
		return nil
	}
	shellName := filepath.Base(shell)

	var rcPath, line string
	switch shellName {
	case "fish":
		rcPath = filepath.Join(home, ".config", "fish", "conf.d", "zvk.fish")
		line = "set -gx PATH " + fishQuote(binDir) + " $PATH\n"
	case "bash":
		filename := ".bashrc"
		if runtime.GOOS == "darwin" {
			filename = ".bash_profile"
		}
		rcPath = filepath.Join(home, filename)
		line = manual + "\n"
	case "zsh":
		rcPath = filepath.Join(home, ".zshrc")
		line = manual + "\n"
	default:
		fmt.Fprintf(stdout, "[zvk] shell '%s' not auto-configured; add to PATH manually:\n  %s\n", shellName, manual)
		return nil
	}

	existing, err := os.ReadFile(rcPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if pathConfigured(existing, binDir) || bytes.Contains(existing, []byte(line)) {
		fmt.Fprintf(stdout, "[zvk] PATH already configured in %s\n", rcPath)
		return nil
	}

	var buf bytes.Buffer
	buf.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		buf.WriteByte('\n')
	}
	buf.WriteString("\n# Added by zvk\n")
	buf.WriteString(line)

	if err := writeUserFile(rcPath, buf.Bytes(), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "[zvk] added %s to PATH in %s\n", binDir, rcPath)
	fmt.Fprintln(stdout, "[zvk] restart your shell or run: exec $SHELL -l")
	return nil
}

// shQuote quotes s for a POSIX shell. Ordinary paths keep the double-quoted
// form zvk has always written; anything else ($, `, ", \, ', spaces, ...) is
// single-quoted, where nothing is special; a ' inside is closed, escaped
// and reopened (the four characters: quote, backslash, quote, quote).
func shQuote(s string) string {
	if safeShellWord(s) {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// fishQuote quotes s for fish, whose single quotes treat only \ and ' specially.
func fishQuote(s string) string {
	if safeShellWord(s) {
		return `"` + s + `"`
	}
	return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`).Replace(s) + "'"
}

func safeShellWord(s string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+@%,:=~", r)) {
			return false
		}
	}
	return s != ""
}

// pathListContains reports whether a PATH-style list (sep ";" on Windows)
// already holds dir, ignoring case and a trailing separator as Windows does.
// expand resolves %VAR% references in entries (nil: none).
func pathListContains(list, dir string, expand func(string) string) bool {
	norm := func(p string) string {
		return strings.ToLower(strings.TrimRight(filepath.Clean(p), `\/`))
	}
	want := norm(dir)
	for _, e := range strings.Split(list, ";") {
		e = strings.TrimSpace(strings.Trim(e, `"`))
		if e == "" {
			continue
		}
		if expand != nil {
			e = expand(e)
		}
		if norm(e) == want {
			return true
		}
	}
	return false
}

// pathConfigured reports whether rc already puts binDir on PATH: some line
// mentions binDir as a whole path, not merely as a prefix of another one
// (e.g. "/home/u/.zvk/bin-old" does not count for "/home/u/.zvk/bin").
func pathConfigured(rc []byte, binDir string) bool {
	for _, line := range strings.Split(string(rc), "\n") {
		for rest := line; ; {
			i := strings.Index(rest, binDir)
			if i < 0 {
				break
			}
			rest = rest[i+len(binDir):]
			if rest == "" || strings.ContainsRune(`":/' $;`+"\t", rune(rest[0])) {
				return true
			}
		}
	}
	return false
}
