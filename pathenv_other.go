//go:build !windows

package main

import "io"

// setupWindowsPath is only reached on Windows (see pathenv_windows.go).
func setupWindowsPath(binDir string, stdout io.Writer) error { return nil }
