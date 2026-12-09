package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func runCombinedStatus(args []string, stdout io.Writer) error {
	tools := []*toolchain{zigTC, goTC, nodeTC}
	jsonMode := len(args) > 0 && (args[0] == "--json" || args[0] == "-j")
	if jsonMode {
		combined := map[string]any{}
		for _, tc := range tools {
			s, err := collectToolStatus(tc)
			if err != nil {
				return err
			}
			combined[tc.name] = s
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(combined)
	}
	for i, tc := range tools {
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		fmt.Fprintf(stdout, "=== %s ===\n", tc.name)
		s, err := collectToolStatus(tc)
		if err != nil {
			return err
		}
		renderToolStatus(tc, s, stdout)
	}
	return nil
}

// ============================================================================
// self-install
// ============================================================================

func runSelfInstall(stdout io.Writer) error {
	currentExe, err := os.Executable()
	if err != nil {
		return err
	}
	currentExe, err = filepath.Abs(currentExe)
	if err != nil {
		return err
	}
	root, err := defaultRoot()
	if err != nil {
		return err
	}
	bd := binDir(root)
	target := filepath.Join(bd, zvkBinaryName())

	if sameFile(currentExe, target) {
		fmt.Fprintf(stdout, "[zvk] already installed at %s\n", target)
	} else {
		if err := os.MkdirAll(bd, 0o755); err != nil {
			return err
		}
		if err := copyFile(currentExe, target, 0o755); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "[zvk] installed to %s\n", target)
	}

	if err := setupPath(bd, stdout); err != nil {
		return err
	}
	if isWindows() {
		refreshWindowsBins(root, stdout)
	}

	// Apply zvk's Claude Code defaults when Claude Code is present. Checked
	// before the skills are written, since those create ~/.claude themselves.
	if claudeCodePresent() {
		configureClaudeCode(stdout)
	}
	// Teach the assistant about the non-toolchain features as on-demand Claude
	// Code skills (best-effort; never fails install). See claudeskill.go.
	installClaudeSkills(root, stdout)

	fmt.Fprintln(stdout, "[zvk] done")
	return nil
}

// refreshWindowsBins re-points the bin entries of every active channel, so a
// new zvk-shim launcher (or the first one, replacing the .cmd wrappers older
// zvk versions wrote) also reaches toolchains the installer does not reinstall.
// Best-effort: a failure prints a warning and leaves that entry as it was.
func refreshWindowsBins(root string, stdout io.Writer) {
	for _, tc := range []*toolchain{zigTC, goTC, nodeTC} {
		if err := tc.refreshBins(root); err != nil {
			fmt.Fprintf(stdout, "[zvk] warning: %s bin entries not refreshed: %v\n", tc.name, err)
		}
	}
}

func (tc *toolchain) refreshBins(root string) error {
	if !pathExists(tc.dirs.channelsDir(root)) {
		return nil
	}
	lock, err := lockToolchain(root, tc.name)
	if err != nil {
		return err
	}
	defer lock.Close()
	for _, ch := range tc.channelNames() {
		ver, err := tc.dirs.readActive(root, ch)
		if err != nil {
			return err
		}
		if ver == "" || !tc.complete(tc.dirs.versionDir(root, ver), ch) {
			continue
		}
		if err := tc.activate(root, ch, ver); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return writeFileAtomic(dst, data, mode)
}

// ============================================================================
// self-update — re-run the canonical installer from source.
//
// Upgrading zvk is "re-run the installer"; self-update is a convenience that
// does exactly that: download install.sh / install.ps1 and execute it. The
// installer manages its own Go and `go install`s the module, so the rebuilt
// binary carries no Mark-of-the-Web (the usual SmartScreen trigger) and its
// sources are hash-verified through GOSUMDB. Keeping the real logic solely in
// the installer means there is one update path, not two that can drift.
// ============================================================================

func runSelfUpdate(args []string, stdout io.Writer) error {
	dryRun := false
	version := "" // empty → installer default (latest)
	for _, a := range args {
		switch {
		case a == "--dry-run":
			dryRun = true
		case a == "--force" || a == "-f":
			// Retained for compatibility; the installer always rebuilds.
		case strings.HasPrefix(a, "--version="):
			version = strings.TrimPrefix(a, "--version=")
		default:
			return usageErrorf("self-update: unknown argument '%s'", a)
		}
	}

	repo := strings.TrimPrefix(modulePath, "github.com/")
	scriptName := "install.sh"
	if isWindows() {
		scriptName = "install.ps1"
	}
	scriptURL := "https://raw.githubusercontent.com/" + repo + "/main/" + scriptName

	fmt.Fprintf(stdout, "[zvk] current %s; self-update re-runs the installer\n", zvkVersion)
	if version != "" {
		fmt.Fprintf(stdout, "[zvk] target version: %s\n", version)
	}
	if dryRun {
		fmt.Fprintf(stdout, "[zvk] dry-run: would run %s from %s (via GOPROXY), or else %s\n", scriptName, modulePath, scriptURL)
		return nil
	}

	tmp, err := os.MkdirTemp("", "zvk-selfupdate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	// Preferred: take the installer from the module itself, through GOPROXY and
	// verified by GOSUMDB. That works where raw.githubusercontent.com is
	// blocked (with a regional GOPROXY), and the script is the one released
	// with the version it installs, not whatever is on main.
	scriptPath := ""
	pinned := version // the exact version handed to the installer
	if root, err := defaultRoot(); err == nil {
		if dir, ver, err := downloadModuleSource(root, tmp, version); err == nil {
			scriptPath = filepath.Join(dir, scriptName)
			pinned = ver
			fmt.Fprintf(stdout, "[zvk] installer: %s from %s@%s (via GOPROXY)\n", scriptName, modulePath, ver)
		} else {
			fmt.Fprintf(stdout, "[zvk] note: module download failed (%v); using %s\n", err, scriptURL)
		}
	}
	if scriptPath == "" {
		script, err := downloadToMemory(scriptURL)
		if err != nil {
			return fmt.Errorf("fetch installer: %w", err)
		}
		scriptPath = filepath.Join(tmp, scriptName)
		if err := os.WriteFile(scriptPath, script, 0o755); err != nil {
			return err
		}
	}

	var cmd *exec.Cmd
	if isWindows() {
		cmd = exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", scriptPath)
	} else {
		cmd = exec.Command("sh", scriptPath)
	}
	cmd.Env = os.Environ()
	if pinned != "" {
		cmd.Env = append(cmd.Env, "ZVK_VERSION="+pinned)
	}
	cmd.Stdout = stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("installer failed: %w", err)
	}

	// Echo the version actually installed. The running binary still reports the
	// OLD zvkVersion (it's baked in at build time), so query the freshly-built
	// binary instead. This makes a no-op upgrade visible — e.g. when GOPROXY
	// serves a cached @latest and the rebuild lands on the same version rather
	// than silently looking like it succeeded.
	root, rerr := defaultRoot()
	if rerr == nil {
		installed := filepath.Join(binDir(root), zvkBinaryName())
		if out, verr := exec.Command(installed, "version").Output(); verr == nil {
			now := strings.TrimSpace(strings.TrimPrefix(string(out), "zvk "))
			switch {
			case version != "" && now != strings.TrimPrefix(version, "v"):
				fmt.Fprintf(stdout, "[zvk] installed %s (requested %s)\n", now, version)
			case now == zvkVersion:
				fmt.Fprintf(stdout, "[zvk] version unchanged: %s (already the newest, or GOPROXY served a cached @latest)\n", now)
			default:
				fmt.Fprintf(stdout, "[zvk] upgraded: %s -> %s\n", zvkVersion, now)
			}
		}
	}
	return nil
}

// downloadModuleSource fetches the zvk module source at version ("" = latest)
// with `go mod download`, which goes through GOPROXY and checks GOSUMDB. It
// returns the extracted (read-only) source dir and the resolved version.
func downloadModuleSource(root, workDir, version string) (dir, resolved string, err error) {
	goExe, err := findGo(root)
	if err != nil {
		return "", "", err
	}
	if version == "" {
		version = "latest"
	}
	cmd := exec.Command(goExe, "mod", "download", "-json", modulePath+"@"+version)
	cmd.Dir = workDir // outside any module
	cmd.Stderr = io.Discard
	out, runErr := cmd.Output()
	var res struct{ Version, Dir, Error string }
	if err := json.Unmarshal(out, &res); err != nil {
		if runErr != nil {
			return "", "", runErr
		}
		return "", "", err
	}
	if res.Error != "" {
		return "", "", errors.New(res.Error)
	}
	if res.Dir == "" || res.Version == "" {
		return "", "", fmt.Errorf("go mod download returned no source dir")
	}
	return res.Dir, res.Version, nil
}

// sameFile reports whether a and b name the same file. A string compare is not
// enough on Windows, where paths are case-insensitive: copying over the running
// zvk.exe there fails with "Access is denied".
func sameFile(a, b string) bool {
	if a == b {
		return true
	}
	ia, err := os.Stat(a)
	if err != nil {
		return false
	}
	ib, err := os.Stat(b)
	return err == nil && os.SameFile(ia, ib)
}
