package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// TestShimHelperProcess is the target the launcher runs in TestShimLauncher:
// it prints the arguments after "--" as JSON and exits 7.
func TestShimHelperProcess(t *testing.T) {
	if os.Getenv("ZVK_SHIM_HELPER") != "1" {
		t.Skip("helper process")
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	json.NewEncoder(os.Stdout).Encode(args)
	os.Exit(7)
}

// TestShimLauncher builds cmd/zvk-shim, installs it as a bin entry the way
// installBin does on Windows, and checks that the arguments (including ones
// needing quoting) and the exit code pass through unchanged. On Windows this
// covers the verbatim command-line forwarding.
func TestShimLauncher(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not on PATH")
	}
	dir := t.TempDir()
	launcherPath := filepath.Join(dir, "launcher"+exeSuffix())
	build := exec.Command(goExe, "build", "-o", launcherPath, "./cmd/zvk-shim")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build zvk-shim: %v\n%s", err, out)
	}
	launcher, err := os.ReadFile(launcherPath)
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bd := filepath.Join(dir, "bin")
	if err := os.Mkdir(bd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeWindowsBin(bd, "tool", launcher, []string{self, "-test.run=^TestShimHelperProcess$", "--"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"plain", "with space", `quo"te`, "", `trailing\`, `c:\path with\`, "x"}
	cmd := exec.Command(filepath.Join(bd, "tool.exe"), want...)
	cmd.Env = append(os.Environ(), "ZVK_SHIM_HELPER=1")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err = cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("exit: %v (want code 7); stdout: %s", err, stdout.String())
	}
	var got []string
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("helper output %q: %v", stdout.String(), err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("args = %q, want %q", got, want)
	}
}

func TestWriteWindowsBin(t *testing.T) {
	bd := t.TempDir()
	exe, shim, cmd := filepath.Join(bd, "go.exe"), filepath.Join(bd, "go.shim"), filepath.Join(bd, "go.cmd")
	argv := []string{`C:\zvk\go\versions\1.0\bin\go.exe`}

	// No launcher and no entry yet: the legacy .cmd wrapper.
	if err := writeWindowsBin(bd, "go", nil, argv); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(cmd); string(b) != "@\"C:\\zvk\\go\\versions\\1.0\\bin\\go.exe\" %*\r\n" {
		t.Fatalf(".cmd = %q", b)
	}
	if fileExists(exe) || fileExists(shim) {
		t.Fatal("fallback must not write a launcher entry")
	}

	// A launcher replaces the wrapper.
	if err := writeWindowsBin(bd, "go", []byte("launcher-v1"), argv); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "launcher-v1" {
		t.Fatalf(".exe = %q", b)
	}
	if b, _ := os.ReadFile(shim); string(b) != argv[0]+"\r\n" {
		t.Fatalf(".shim = %q", b)
	}
	if fileExists(cmd) {
		t.Fatal("legacy .cmd left behind")
	}

	// Retargeting with the same launcher leaves the (possibly running) .exe alone.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(exe, old, old); err != nil {
		t.Fatal(err)
	}
	argv2 := []string{`C:\zvk\node\versions\2.0\node.exe`, `C:\zvk\node\versions\2.0\node_modules\npm\bin\npm-cli.js`}
	if err := writeWindowsBin(bd, "go", []byte("launcher-v1"), argv2); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(exe); !info.ModTime().Equal(old) {
		t.Fatal("unchanged launcher was rewritten")
	}
	if b, _ := os.ReadFile(shim); string(b) != argv2[0]+"\r\n"+argv2[1]+"\r\n" {
		t.Fatalf(".shim = %q", b)
	}

	// Without a launcher (zvk built by plain go install) an existing entry is
	// retargeted rather than downgraded to a .cmd wrapper.
	if err := writeWindowsBin(bd, "go", nil, argv); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(shim); string(b) != argv[0]+"\r\n" || fileExists(cmd) {
		t.Fatalf(".shim = %q, .cmd exists = %v", b, fileExists(cmd))
	}
}
