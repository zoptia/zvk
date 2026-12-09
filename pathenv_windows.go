package main

import (
	"errors"
	"fmt"
	"io"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// setupWindowsPath prepends binDir to the user's PATH (HKCU\Environment\Path),
// keeping the value's type (REG_EXPAND_SZ, so %USERPROFILE%-style entries
// keep working), and tells running programs (Explorer, new terminals) that
// the environment changed. The installer also puts binDir on the PATH of the
// PowerShell session it runs in.
func setupWindowsPath(binDir string, stdout io.Writer) error {
	key, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("open HKCU\\Environment: %w", err)
	}
	defer key.Close()
	old, typ, err := key.GetStringValue("Path")
	switch {
	case errors.Is(err, registry.ErrNotExist):
		old, typ = "", registry.EXPAND_SZ
	case err != nil:
		return fmt.Errorf("read user PATH: %w", err)
	}
	expand := func(s string) string {
		if v, err := registry.ExpandString(s); err == nil {
			return v
		}
		return s
	}
	if pathListContains(old, binDir, expand) {
		fmt.Fprintf(stdout, "[zvk] %s already on the user PATH\n", binDir)
		return nil
	}
	updated := binDir
	if old != "" {
		updated += ";" + old
	}
	if typ == registry.EXPAND_SZ {
		err = key.SetExpandStringValue("Path", updated)
	} else {
		err = key.SetStringValue("Path", updated)
	}
	if err != nil {
		return fmt.Errorf("write user PATH: %w", err)
	}
	broadcastEnvironmentChange()
	fmt.Fprintf(stdout, "[zvk] added %s to the user PATH\n", binDir)
	fmt.Fprintln(stdout, "[zvk] open a new terminal to pick it up")
	return nil
}

// broadcastEnvironmentChange sends WM_SETTINGCHANGE("Environment") so that
// Explorer, and the terminals it starts, reload the user environment.
func broadcastEnvironmentChange() {
	const (
		hwndBroadcast      = 0xffff
		wmSettingChange    = 0x001a
		smtoAbortIfHung    = 0x0002
		broadcastTimeoutMs = 5000
	)
	env, err := windows.UTF16PtrFromString("Environment")
	if err != nil {
		return
	}
	var result uintptr
	windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW").Call(
		hwndBroadcast, wmSettingChange, 0, uintptr(unsafe.Pointer(env)),
		smtoAbortIfHung, broadcastTimeoutMs, uintptr(unsafe.Pointer(&result)))
}
