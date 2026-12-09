// zvk-shim is the launcher behind zvk's Windows bin\ entries.
//
// Windows users cannot create symlinks without privileges, so zvk copies this
// program to bin\<tool>.exe and writes the real command next to it in
// bin\<tool>.shim: the target executable on the first line, then any arguments
// to put before the user's (one per line). Switching versions rewrites only
// the .shim file, never a possibly running .exe.
//
// A real .exe, unlike the .cmd batch files zvk used before, can be started by
// programs that do not go through cmd.exe (Node's spawn, Go's exec.Command
// without a shell), and Ctrl-C does not ask "Terminate batch job (Y/N)?".
//
// The launcher uses only the standard library and golang.org/x/sys so that
// `go install` builds it from the module zvk itself is built from.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
)

func main() {
	os.Exit(run())
}

func run() int {
	self, err := os.Executable()
	if err != nil {
		return fail(err)
	}
	sidecar := strings.TrimSuffix(self, filepath.Ext(self)) + ".shim"
	data, err := os.ReadFile(sidecar)
	if errors.Is(err, os.ErrNotExist) {
		return fail(fmt.Errorf("%s not found; zvk copies this launcher to bin\\<tool>.exe and writes its target there (repair with: zvk self-install)", sidecar))
	}
	if err != nil {
		return fail(err)
	}
	target, prefix, err := parseSidecar(data)
	if err != nil {
		return fail(fmt.Errorf("%s: %w", sidecar, err))
	}

	cmd := exec.Command(target)
	cmd.Args = append(append([]string{target}, prefix...), os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	passCommandLine(cmd, prefix)
	// Ctrl-C reaches every process attached to the console; the child decides
	// what it means, and the launcher just reports how the child exited. This
	// must be Notify, not Ignore: on Windows an ignored Ctrl-C falls through to
	// the default handler, which would kill the launcher (and, via the job,
	// the child before it can clean up).
	signal.Notify(make(chan os.Signal, 1), os.Interrupt)
	if err := cmd.Start(); err != nil {
		return fail(err)
	}
	tieLifetime(cmd.Process.Pid)
	if err := cmd.Wait(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		return fail(err)
	}
	return 0
}

// parseSidecar reads the .shim format: the target on the first line, then one
// argument per line. Lines may end in \r\n; blank lines are ignored.
func parseSidecar(data []byte) (string, []string, error) {
	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		if l = strings.TrimRight(l, "\r"); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return "", nil, errors.New("no target")
	}
	return lines[0], lines[1:], nil
}

func fail(err error) int {
	fmt.Fprintf(os.Stderr, "zvk-shim: %v\n", err)
	return 127
}
