package main

import "strings"

// commandTail returns a Windows command line without its program name, parsed
// the way CommandLineToArgvW and the C runtime do: a quoted name runs to the
// next quote (no escapes), an unquoted one to the first space or tab.
//
// The launcher forwards this tail verbatim instead of re-quoting os.Args, so a
// target that parses its command line differently from Go still sees exactly
// what the caller wrote.
func commandTail(cmdline string) string {
	i := 0
	if strings.HasPrefix(cmdline, `"`) {
		if j := strings.IndexByte(cmdline[1:], '"'); j >= 0 {
			i = j + 2
		} else {
			return ""
		}
	} else {
		for i < len(cmdline) && cmdline[i] != ' ' && cmdline[i] != '\t' {
			i++
		}
	}
	return strings.TrimLeft(cmdline[i:], " \t")
}
