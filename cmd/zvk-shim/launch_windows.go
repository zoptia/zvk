package main

import (
	"os/exec"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// passCommandLine hands the caller's arguments to the target exactly as they
// were written, rather than as Go re-quotes os.Args.
func passCommandLine(cmd *exec.Cmd, prefix []string) {
	parts := []string{syscall.EscapeArg(cmd.Path)}
	for _, a := range prefix {
		parts = append(parts, syscall.EscapeArg(a))
	}
	if tail := commandTail(windows.UTF16PtrToString(windows.GetCommandLine())); tail != "" {
		parts = append(parts, tail)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: strings.Join(parts, " ")}
}

// tieLifetime puts the child in a job that is killed when the launcher exits,
// so stopping the launcher by PID (as a parent stopping what it started does)
// also stops the real tool. Silent breakaway keeps the child's own children
// out of the job: daemons a tool starts outlive it, as they would without
// the launcher. Best-effort; a failure only loses this cleanup.
func tieLifetime(pid int) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		windows.CloseHandle(job)
		return
	}
	defer windows.CloseHandle(proc)
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		windows.CloseHandle(job)
	}
	// On success the job handle stays open until the launcher exits.
}
