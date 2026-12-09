package main

import (
	"reflect"
	"testing"
)

func TestCommandTail(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`go.exe version`, `version`},
		{`go version`, `version`},
		{`"C:\Program Files\zvk\bin\go.exe" env  "GO PATH"`, `env  "GO PATH"`},
		{`"C:\a b\go.exe"`, ``},
		{"go\t\t-x", `-x`},
		{`C:\zvk\bin\npm.exe  install "a\"b" c\\`, `install "a\"b" c\\`},
		{`"unterminated name`, ``},
		{``, ``},
	} {
		if got := commandTail(c.in); got != c.want {
			t.Errorf("commandTail(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseSidecar(t *testing.T) {
	target, args, err := parseSidecar([]byte("C:\\n\\node.exe\r\nC:\\n\\npm-cli.js\r\n\r\n"))
	if err != nil || target != `C:\n\node.exe` || !reflect.DeepEqual(args, []string{`C:\n\npm-cli.js`}) {
		t.Fatalf("got %q %q %v", target, args, err)
	}
	if _, _, err := parseSidecar([]byte("\r\n")); err == nil {
		t.Fatal("empty sidecar accepted")
	}
}
