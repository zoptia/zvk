//go:build !windows

package main

import "os/exec"

// Off Windows zvk uses symlinks, so these are no-ops; the launcher still
// builds there so that its behavior can be tested.

func passCommandLine(cmd *exec.Cmd, prefix []string) {}

func tieLifetime(pid int) {}
