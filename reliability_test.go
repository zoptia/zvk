package main

import (
	"crypto/ed25519"
	"encoding/base64"

	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"golang.org/x/crypto/blake2b"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func putFile(t *testing.T, name, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUnsafeNames(t *testing.T) {
	for _, name := range []string{"", ".", "..", "../outside", `..\outside`, "/tmp/key", `C:\key`, "key:stream", "NUL", "COM1.txt", "COM¹.txt", "NUL .txt", "name.", "name ", "key\nname"} {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			if validateName("name", name) == nil {
				t.Fatal("accepted unsafe name")
			}
			if name != "" {
				if err := runSSHKeygen([]string{"--name", name}, io.Discard); err == nil {
					t.Fatal("keygen accepted unsafe name")
				}
			}
			if _, err := requireName([]string{name}, "usage"); err == nil {
				t.Fatal("accepted unsafe SSH name")
			}
			if err := toolchainUninstall(zigTC, name, io.Discard); err == nil {
				t.Fatal("uninstall accepted unsafe version")
			}
		})
	}
	for _, name := range []string{"go1.25.0", "0.16.0-dev.123+abcd", "id_ed25519_work", "v24.1.0"} {
		if err := validateName("name", name); err != nil {
			t.Fatal(err)
		}
	}
}

func tarBytes(t *testing.T, headers ...*tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, h := range headers {
		if h.Mode == 0 {
			h.Mode = 0o755
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := w.Write(bytes.Repeat([]byte("x"), int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestArchiveConfinement(t *testing.T) {
	for _, entries := range [][]*tar.Header{
		{{Name: "../outside", Typeflag: tar.TypeReg, Size: 1}},
		{{Name: `..\outside`, Typeflag: tar.TypeReg, Size: 1}},
		{{Name: "/outside", Typeflag: tar.TypeReg, Size: 1}},
		{{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../outside"}, {Name: "link/file", Typeflag: tar.TypeReg, Size: 1}},
		{{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/tmp"}},
		{{Name: "link", Typeflag: tar.TypeLink, Linkname: "../outside"}},
	} {
		dest := t.TempDir()
		if err := extractTar(bytes.NewReader(tarBytes(t, entries...)), dest, 0); err == nil {
			t.Fatalf("accepted unsafe archive: %+v", entries[0])
		}
	}
	// Confinement also applies to symlinks that were already present.
	if runtime.GOOS == "windows" {
		return
	}
	outside, dest := t.TempDir(), t.TempDir()
	putFile(t, filepath.Join(outside, "keep"), "original")
	if err := os.Symlink(outside, filepath.Join(dest, "link")); err != nil {
		t.Fatal(err)
	}
	data := tarBytes(t, &tar.Header{Name: "link/keep", Typeflag: tar.TypeReg, Size: 1})
	if err := extractTar(bytes.NewReader(data), dest, 0); err == nil {
		t.Fatal("wrote through escaping symlink")
	}
	got, _ := os.ReadFile(filepath.Join(outside, "keep"))
	if string(got) != "original" {
		t.Fatal("outside file modified")
	}
}

func TestArchiveInternalLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unprivileged Windows cannot create symlinks")
	}
	dest := t.TempDir()
	data := tarBytes(t,
		&tar.Header{Name: "pkg/lib/tool", Typeflag: tar.TypeReg, Size: 3},
		&tar.Header{Name: "pkg/bin/tool", Typeflag: tar.TypeSymlink, Linkname: "../lib/tool"},
		&tar.Header{Name: "pkg/hard", Typeflag: tar.TypeLink, Linkname: "pkg/lib/tool"},
	)
	if err := extractTar(bytes.NewReader(data), dest, 1); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"lib/tool", "bin/tool", "hard"} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || string(got) != "xxx" {
			t.Fatalf("%s: %q %v", name, got, err)
		}
	}
}

func zipBytes(t *testing.T, names ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, name := range names {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("payload")); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestZipConfinement(t *testing.T) {
	for _, name := range []string{"../outside", `..\outside`, "C:/outside", "/outside"} {
		if err := extractZip(zipBytes(t, name), t.TempDir(), 0); err == nil {
			t.Fatalf("accepted %s", name)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testToolchain() *toolchain {
	return &toolchain{
		name: "test", dirs: toolDirs{name: "test"}, channels: []channelInfo{{name: "stable"}}, defaultChannel: "stable",
		isInstalled: func(dir string) bool { return fileExists(filepath.Join(dir, "tool")) },
		bins: func(string) []binSpec {
			return []binSpec{{link: "test-tool", exe: func() string { return "tool" }}, {link: "test-helper", exe: func() string { return "helper" }}}
		},
	}
}

// putLauncher gives root a (fake) zvk-shim launcher, so that on Windows bin
// entries are <link>.exe + <link>.shim as in a real install, not the .cmd
// fallback. It is unused elsewhere.
func putLauncher(t *testing.T, root string) {
	t.Helper()
	putFile(t, filepath.Join(binDir(root), shimLauncherName), "launcher")
}

// binTargetFile is the file that records where bin/<link> points: the symlink
// itself on POSIX, the .shim file on Windows.
func binTargetFile(root, link string) string {
	if isWindows() {
		return filepath.Join(binDir(root), link+".shim")
	}
	return filepath.Join(binDir(root), link)
}

func TestInstallFailureRetryAndActivation(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ZVK_ROOT", root)
	t.Setenv("ZVK_NO_MODIFY_PATH", "1")
	tc := testToolchain()
	data := zipBytes(t, "tool", "../escape")
	asset := toolAsset{version: "1.0", url: "https://unused.invalid/archive.zip", filename: "archive.zip"}
	tc.resolve = func(string, string) (toolAsset, error) { asset.sha256 = sha256Hex(data); return asset, nil }
	oldClient := httpClient
	httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})}
	defer func() { httpClient = oldClient }()
	if err := toolchainInstall(tc, "stable", "latest", io.Discard); err == nil {
		t.Fatal("accepted broken archive")
	}
	if pathExists(tc.dirs.versionDir(root, "1.0")) {
		t.Fatal("published partial install")
	}
	if active, err := tc.dirs.readActive(root, "stable"); err != nil || active != "" {
		t.Fatalf("activated broken install: %q %v", active, err)
	}
	// A valid archive missing the helper must not be published either.
	data = zipBytes(t, "tool")
	if err := toolchainInstall(tc, "stable", "latest", io.Discard); err == nil {
		t.Fatal("accepted incomplete payload")
	}
	// Repair a partial installation left by an older release.
	putFile(t, filepath.Join(tc.dirs.versionDir(root, "1.0"), "tool"), "partial")
	data = zipBytes(t, "tool", "helper")
	if err := toolchainInstall(tc, "stable", "latest", io.Discard); err != nil {
		t.Fatal(err)
	}
	if active, err := tc.dirs.readActive(root, "stable"); err != nil || active != "1.0" {
		t.Fatalf("activation: %q %v", active, err)
	}
	if err := toolchainUninstall(tc, "1.0", io.Discard); err == nil {
		t.Fatal("removed active version")
	}
	// A malformed upstream version must fail before making a request.
	tc.resolve = func(string, string) (toolAsset, error) { return toolAsset{version: "../escape"}, nil }
	if err := toolchainInstall(tc, "stable", "latest", io.Discard); err == nil {
		t.Fatal("accepted unsafe upstream version")
	}
	entries, err := os.ReadDir(filepath.Join(root, tc.name))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".install-") {
			t.Fatalf("left staging directory: %s", e.Name())
		}
	}
}

func TestActivationFailurePreservesOldVersion(t *testing.T) {
	root := t.TempDir()
	tc := testToolchain()
	for _, version := range []string{"1.0", "2.0"} {
		for _, name := range []string{"tool", "helper"} {
			putFile(t, filepath.Join(tc.dirs.versionDir(root, version), name), version)
		}
	}
	putLauncher(t, root)
	if err := tc.activate(root, "stable", "1.0"); err != nil {
		t.Fatal(err)
	}
	obstruction := filepath.Join(binDir(root), binEntryName("test-helper"))
	if err := os.Remove(obstruction); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(obstruction, "keep"), "keep")
	if err := tc.activate(root, "stable", "2.0"); err == nil {
		t.Fatal("replaced non-empty directory")
	}
	active, err := tc.dirs.readActive(root, "stable")
	if err != nil || active != "1.0" {
		t.Fatalf("lost original mapping: %q %v", active, err)
	}
	if !fileExists(filepath.Join(obstruction, "keep")) {
		t.Fatal("deleted obstruction")
	}
}

func TestVersionSymlinkRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unprivileged Windows cannot create symlinks")
	}
	root, outside := t.TempDir(), t.TempDir()
	t.Setenv("ZVK_ROOT", root)
	tc := testToolchain()
	putFile(t, filepath.Join(outside, "tool"), "keep")
	if err := os.MkdirAll(tc.dirs.versionsDir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, tc.dirs.versionDir(root, "1.0")); err != nil {
		t.Fatal(err)
	}
	if err := toolchainUninstall(tc, "1.0", io.Discard); err == nil {
		t.Fatal("accepted version symlink")
	}
	if !fileExists(filepath.Join(outside, "tool")) {
		t.Fatal("deleted outside file")
	}
}

func TestLockHelper(t *testing.T) {
	root := os.Getenv("ZVK_TEST_LOCK_ROOT")
	if root == "" {
		return
	}
	f, err := lockToolchain(root, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fmt.Println("locked")
	var b [1]byte
	os.Stdin.Read(b[:])
}

func TestProcessLockReleasedAfterCrash(t *testing.T) {
	root := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockHelper$")
	cmd.Env = append(os.Environ(), "ZVK_TEST_LOCK_ROOT="+root)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "locked\n" {
		t.Fatalf("lock helper: %q %v", line, err)
	}
	if f, err := lockToolchain(root, "test"); err == nil {
		f.Close()
		t.Fatal("acquired held lock")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	f, err := lockToolchain(root, "test")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestReceiveConcurrentNames(t *testing.T) {
	dir := t.TempDir()
	putFile(t, filepath.Join(dir, "file.txt"), "original")
	putFile(t, filepath.Join(dir, "file-001.txt"), "also original")
	h := newReceiveHandler(serveOptions{quiet: true, maxBytes: 1024}, dir, true, func() {})
	const count = 20
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/file.txt", strings.NewReader(fmt.Sprintf("body-%d", i))))
			if w.Code != 200 {
				t.Errorf("upload: %d %s", w.Code, w.Body.String())
			}
		}(i)
	}
	wg.Wait()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != count+2 {
		t.Fatalf("lost uploads: got %d files", len(entries))
	}
	contents := map[string]bool{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		contents[string(b)] = true
	}
	if len(contents) != count+2 || !contents["original"] || !contents["also original"] {
		t.Fatalf("overwritten bodies: %v", contents)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection interrupted") }

func TestReceiveFailureAndLimitPreserveDestination(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "out")
	putFile(t, dest, "original")
	if _, _, err := receiveBody(dest, false, "/", 1, io.MultiReader(strings.NewReader("partial"), failingReader{})); err == nil {
		t.Fatal("accepted failed read")
	}
	var stops atomic.Int32
	h := newReceiveHandler(serveOptions{quiet: true, once: true, maxBytes: 3}, dest, false, func() { stops.Add(1) })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/", strings.NewReader("large")))
	if w.Code != 413 || stops.Load() != 0 {
		t.Fatalf("limit handling: %d, stops %d", w.Code, stops.Load())
	}
	b, _ := os.ReadFile(dest)
	if string(b) != "original" {
		t.Fatal("overwrote destination on failure")
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("PUT", "/", strings.NewReader("new")))
	if w.Code != 200 || stops.Load() != 1 {
		t.Fatalf("retry: %d stops %d", w.Code, stops.Load())
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/", strings.NewReader("bad")))
	if w.Code != 409 {
		t.Fatalf("accepted second transfer: %d", w.Code)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("left partial uploads: %v", entries)
	}
}

type blockingReader struct {
	started chan struct{}
	release chan struct{}
	sent    bool
}

func (b *blockingReader) Read(p []byte) (int, error) {
	if b.sent {
		return 0, io.EOF
	}
	close(b.started)
	<-b.release
	b.sent = true
	return copy(p, "body"), nil
}

func TestReceiveOnceRejectsConcurrentTransfer(t *testing.T) {
	var stops atomic.Int32
	h := newReceiveHandler(serveOptions{quiet: true, once: true, maxBytes: 1024}, t.TempDir(), true, func() { stops.Add(1) })
	body := &blockingReader{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	first := httptest.NewRecorder()
	go func() { defer close(done); h.ServeHTTP(first, httptest.NewRequest("POST", "/one", body)) }()
	<-body.started
	second := httptest.NewRecorder()
	h.ServeHTTP(second, httptest.NewRequest("POST", "/two", strings.NewReader("second")))
	close(body.release)
	<-done
	if second.Code != 409 || first.Code != 200 || stops.Load() != 1 {
		t.Fatalf("first=%d second=%d stops=%d", first.Code, second.Code, stops.Load())
	}
}

func TestActivationRollsBackAfterWriteFailure(t *testing.T) {
	root := t.TempDir()
	tc := testToolchain()
	putLauncher(t, root)
	if err := tc.activate(root, "stable", "1.0"); err != nil {
		t.Fatal(err)
	}
	primary := binTargetFile(root, "test-tool")
	before, err := snapshotEntry(primary)
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(binDir(root), binEntryName("test-helper"))
	if err := os.Remove(helper); err != nil {
		t.Fatal(err)
	}
	// Inject an obstruction after preflight and after the first bin was replaced.
	tc.bins = func(string) []binSpec {
		return []binSpec{
			{link: "test-tool", exe: func() string { return "new-tool" }},
			{link: "test-helper", exe: func() string {
				if err := os.Mkdir(helper, 0o755); err != nil {
					t.Fatal(err)
				}
				return "helper"
			}},
		}
	}
	if err := tc.activate(root, "stable", "2.0"); err == nil {
		t.Fatal("expected write failure")
	}
	active, err := tc.dirs.readActive(root, "stable")
	if err != nil || active != "1.0" {
		t.Fatalf("lost channel: %q %v", active, err)
	}
	after, err := snapshotEntry(primary)
	if err != nil {
		t.Fatal(err)
	}
	if after.link != before.link || !bytes.Equal(after.data, before.data) {
		t.Fatal("did not restore primary entry")
	}
	if pathExists(helper) {
		t.Fatal("did not restore missing helper")
	}
}

func TestAtomicSymlinkPreservesDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unprivileged Windows cannot create symlinks")
	}
	dir := t.TempDir()
	entry := filepath.Join(dir, "entry")
	putFile(t, filepath.Join(entry, "keep"), "keep")
	if err := replaceSymlink("new-target", entry); err == nil {
		t.Fatal("replaced directory")
	}
	if !fileExists(filepath.Join(entry, "keep")) {
		t.Fatal("deleted existing directory")
	}
}

func TestChannelValidation(t *testing.T) {
	dir := t.TempDir()
	if err := setActiveVersion(dir, "../escape", "1.0"); err == nil {
		t.Fatal("accepted unsafe channel")
	}
	if err := setActiveVersion(dir, "stable", "../escape"); err == nil {
		t.Fatal("accepted unsafe version")
	}
	if _, err := readActiveVersion(dir, "../escape"); err == nil {
		t.Fatal("read unsafe channel")
	}
	if runtime.GOOS == "windows" {
		putFile(t, filepath.Join(dir, "stable.txt"), "../escape")
	} else {
		if err := os.Symlink("../../escape", filepath.Join(dir, "stable")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := readActiveVersion(dir, "stable"); err == nil {
		t.Fatal("accepted corrupted channel")
	}
}

func TestReceiveMethodsAndNames(t *testing.T) {
	dir := t.TempDir()
	h := newReceiveHandler(serveOptions{quiet: true, maxBytes: 1024}, dir, true, func() {})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 405 || w.Header().Get("Allow") != "POST, PUT" {
		t.Fatal("missing method rejection")
	}
	for _, name := range []string{"/../", "/NUL", `/..\outside`, "/file:stream", "/.zvk-upload-private"} {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", name, strings.NewReader("data")))
		if w.Code != 200 {
			t.Fatalf("name %q: %d", name, w.Code)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "body-") {
			t.Fatalf("unsafe name preserved: %s", e.Name())
		}
	}
}

func TestServeLimitArguments(t *testing.T) {
	opts, _, err := parseServeArgs([]string{"--receive", "out"})
	if err != nil || opts.maxBytes != 1<<30 {
		t.Fatalf("default limit: %+v %v", opts, err)
	}
	for _, value := range []string{"-1", "abc", "9223372036854775808"} {
		if _, _, err := parseServeArgs([]string{"--max-bytes", value}); err == nil {
			t.Fatalf("accepted %q", value)
		}
	}
	opts, _, err = parseServeArgs([]string{"--max-bytes=0"})
	if err != nil || opts.maxBytes != 0 {
		t.Fatal("cannot disable limit")
	}
}

// A served tree is reachable only under the random token, which the rest of
// the server never sees; receive mode is guarded the same way.
func TestServeRequiresAccessToken(t *testing.T) {
	dir := t.TempDir()
	putFile(t, filepath.Join(dir, "report.html"), "secret report")
	putFile(t, filepath.Join(dir, "sub", "page.html"), "sub page")
	opts := serveOptions{quiet: true}
	token, err := serveToken(opts)
	if err != nil || len(token) != 24 {
		t.Fatalf("token %q %v", token, err)
	}
	if other, _ := serveToken(opts); other == token {
		t.Fatal("tokens repeat")
	}
	if none, _ := serveToken(serveOptions{noToken: true}); none != "" {
		t.Fatal("--no-token still made a token")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	h := requireToken(token, true, http.FileServerFS(hiddenDotfilesFS{root.FS()}))
	get := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}
	for _, path := range []string{"/", "/report.html", "/sub/page.html", "/" + token + "x/report.html", "/" + token[:23] + "/report.html", "/x/" + token + "/report.html"} {
		if rec := get("GET", path); rec.Code != 404 || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("GET %s: %d %q", path, rec.Code, rec.Body.String())
		}
	}
	if rec := get("GET", "/"+token+"/report.html"); rec.Code != 200 || rec.Body.String() != "secret report" {
		t.Fatalf("with token: %d %q", rec.Code, rec.Body.String())
	}
	if rec := get("GET", "/"+token+"/sub/page.html"); rec.Code != 200 || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("sub page: %d %v", rec.Code, rec.Header())
	}
	if rec := get("GET", "/"+token); rec.Code != 301 || rec.Header().Get("Location") != "/"+token+"/" {
		t.Fatalf("bare token: %d %v", rec.Code, rec.Header())
	}
	if rec := get("GET", "/"+token+"/"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "report.html") {
		t.Fatalf("listing: %d %q", rec.Code, rec.Body.String())
	}

	inbox := t.TempDir()
	rh := requireToken(token, true, newReceiveHandler(serveOptions{quiet: true, maxBytes: 1024}, inbox, true, func() {}))
	post := func(path string) int {
		rec := httptest.NewRecorder()
		rh.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader("data")))
		return rec.Code
	}
	if code := post("/evil.sh"); code != 404 {
		t.Fatalf("upload without token: %d", code)
	}
	if code := post("/" + token + "/ok.txt"); code != 200 || !fileExists(filepath.Join(inbox, "ok.txt")) {
		t.Fatalf("upload with token: %d", code)
	}
	if code := post("/" + token); code != 200 {
		t.Fatalf("upload to bare token: %d", code)
	}
	entries, _ := os.ReadDir(inbox)
	if len(entries) != 2 {
		t.Fatalf("inbox: %v", entries)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), token) {
			t.Fatalf("token leaked into a file name: %s", e.Name())
		}
	}
}

type failedResponse struct{ http.ResponseWriter }

func (w failedResponse) Write([]byte) (int, error) { return 0, errors.New("client disconnected") }

func TestTransferSuccess(t *testing.T) {
	for _, status := range []int{200, 206, 301, 404, 500} {
		w := &transferResponse{ResponseWriter: httptest.NewRecorder()}
		w.WriteHeader(status)
		w.Write([]byte("body"))
		if w.successful() != (status == 200 || status == 206) {
			t.Fatalf("status %d", status)
		}
	}
	w := &transferResponse{ResponseWriter: failedResponse{httptest.NewRecorder()}}
	w.Write([]byte("body"))
	if w.successful() {
		t.Fatal("disconnected client counted as successful")
	}
}

// pipeListener exercises the real HTTP server lifecycle without opening a port.
type pipeListener struct {
	conn     net.Conn
	accepted bool
	closed   chan struct{}
	once     sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return l.conn, nil
	}
	<-l.closed
	return nil, net.ErrClosed
}
func (l *pipeListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestShutdownWaitsForResponse(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ln := &pipeListener{conn: server, closed: make(chan struct{})}
	srv := &http.Server{}
	stop, stopped := serverStop(srv)
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "saved")
		stop()
		close(started)
		<-release
	})
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	defer srv.Close()
	response := make(chan string, 1)
	go func() {
		if _, err := fmt.Fprint(client, "GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"); err != nil {
			response <- err.Error()
			return
		}
		resp, err := http.ReadResponse(bufio.NewReader(client), nil)
		if err != nil {
			response <- err.Error()
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			response <- err.Error()
			return
		}
		response <- string(body)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}
	select {
	case <-stopped:
		t.Fatal("shutdown finished before handler")
	default:
	}
	unblock()
	if got := <-response; got != "saved" {
		t.Fatalf("response was cut short: %q", got)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not complete")
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		t.Fatal(err)
	}
}

func TestInstallPrunesOldNightlies(t *testing.T) {
	root := t.TempDir()
	mk := func(v string) {
		putFile(t, filepath.Join(zigDirs.versionDir(root, v), zigExeName()), "x")
	}
	const (
		stable, oldStable  = "0.17.1", "0.16.0"
		newest, old, older = "0.18.0-dev.30+ccc", "0.18.0-dev.20+bbb", "0.18.0-dev.10+aaa"
		pinned             = "0.18.0-dev.5+ddd"
	)
	for _, v := range []string{stable, oldStable, newest, old, older, pinned} {
		mk(v)
	}
	putFile(t, filepath.Join(zigDirs.versionsDir(root), "0.18.0-dev.1+file"), "not a directory")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(zigDirs.setActive(root, "release", pinned)) // a channel still points at an old nightly
	must(zigDirs.setActive(root, "nightly", newest))
	exists := func(v string) bool { return pathExists(zigDirs.versionDir(root, v)) }

	// Installing a stable release prunes nothing.
	zigTC.pruneRolling(root, stable, io.Discard)
	for _, v := range []string{old, older} {
		if !exists(v) {
			t.Fatalf("%s removed by a stable install", v)
		}
	}

	var out bytes.Buffer
	zigTC.pruneRolling(root, newest, &out)
	for _, v := range []string{old, older} {
		if exists(v) {
			t.Errorf("superseded nightly %s kept", v)
		}
		if !strings.Contains(out.String(), "removed old version "+v) {
			t.Errorf("removal of %s not reported:\n%s", v, out.String())
		}
	}
	for _, v := range []string{stable, oldStable, newest, pinned} {
		if !exists(v) {
			t.Errorf("%s must be kept", v)
		}
	}
	if !fileExists(filepath.Join(zigDirs.versionsDir(root), "0.18.0-dev.1+file")) {
		t.Error("non-directory entry removed")
	}

	// Go and Node have no rolling versions.
	if goTC.rolling != nil || nodeTC.rolling != nil {
		t.Error("only zig should prune versions")
	}
}

func TestZigReleaseNotesFallBackWithinSeries(t *testing.T) {
	url := func(v string) string { return "https://ziglang.org/download/" + v + "/release-notes.html" }
	for version, want := range map[string][]string{
		"0.17.0":                    {url("0.17.0")},
		"0.17.1":                    {url("0.17.1"), url("0.17.0")},
		"0.15.2":                    {url("0.15.2"), url("0.15.1"), url("0.15.0")},
		"0.18.0-dev.1295+1fb0e6330": {url("0.18.0")},
	} {
		if got := zigReleaseNotesURLs(version); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s: got %v, want %v", version, got, want)
		}
	}

	// Only 0.15.1 publishes notes for the 0.15 series.
	var asked []string
	get := func(u string) ([]byte, error) {
		asked = append(asked, u)
		if u == url("0.15.1") {
			return []byte("notes"), nil
		}
		return nil, fmt.Errorf("http %s: 404 Not Found", u)
	}
	data, from, err := fetchZigReleaseNotes("0.15.2", get)
	if err != nil || string(data) != "notes" || from != url("0.15.1") || len(asked) != 2 {
		t.Fatalf("data=%q from=%s err=%v asked=%v", data, from, err, asked)
	}
	if _, _, err := fetchZigReleaseNotes("0.13.0", get); err == nil || !strings.Contains(err.Error(), url("0.13.0")) {
		t.Fatalf("expected the exact version's error, got %v", err)
	}
}

func TestZipParallelExtraction(t *testing.T) {
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	want := map[string]string{}
	for i := range 600 {
		name := fmt.Sprintf("go/d%d/sub%d/f%d.txt", i%7, i%13, i)
		want[filepath.FromSlash(strings.TrimPrefix(name, "go/"))] = strings.Repeat(fmt.Sprint(i), i%50+1)
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		f.Write([]byte(want[filepath.FromSlash(strings.TrimPrefix(name, "go/"))]))
	}
	if _, err := w.Create("go/empty/"); err != nil {
		t.Fatal(err)
	}
	w.Close()

	dest := t.TempDir()
	if err := extractZip(b.Bytes(), dest, 1); err != nil {
		t.Fatal(err)
	}
	for name, content := range want {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || string(got) != content {
			t.Fatalf("%s: %q, %v", name, got, err)
		}
	}
	if info, err := os.Stat(filepath.Join(dest, "empty")); err != nil || !info.IsDir() {
		t.Fatalf("empty dir not created: %v", err)
	}

	// Two entries resolving to the same path would race between workers.
	if err := extractZip(zipBytes(t, "a/x", "b/x"), t.TempDir(), 1); err == nil {
		t.Fatal("duplicate entries after strip accepted")
	}
}

func TestDownloadStallAndLargeBody(t *testing.T) {
	big := bytes.Repeat([]byte("z"), 3<<20)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/big" {
			w.Write(big)
			return
		}
		w.Header().Set("Content-Length", "1000")
		w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		select { // then go silent
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	old := stallTimeout
	stallTimeout = 200 * time.Millisecond
	defer func() { stallTimeout = old }()

	got, err := downloadWithProgress(srv.URL+"/big", "[t]", io.Discard)
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("large body: %d bytes, %v", len(got), err)
	}
	start := time.Now()
	if _, err := downloadToMemory(srv.URL + "/stall"); err == nil || !strings.Contains(err.Error(), "no data received") {
		t.Fatalf("stalled download: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("stall not detected promptly")
	}
}

func TestUserFileWritesFollowLinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "dotfiles", "bashrc")
	link := filepath.Join(dir, ".bashrc")
	if err := os.Symlink(target, link); err != nil { // dangling until written
		t.Skip("symlinks unsupported:", err)
	}
	if err := writeUserFile(link, []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink replaced")
	}
	if got, _ := os.ReadFile(target); string(got) != "one\n" {
		t.Fatalf("target: %q", got)
	}
	if info, _ := os.Stat(target); !isWindows() && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v", info.Mode())
	}
}

func TestPathConfiguredIsExact(t *testing.T) {
	bin := "/home/u/.zvk/bin"
	for rc, want := range map[string]bool{
		`export PATH="/home/u/.zvk/bin:$PATH"`:     true,
		`fish_add_path /home/u/.zvk/bin`:           true,
		`export PATH="/home/u/.zvk/bin-old:$PATH"`: false,
		`# nothing here`:                           false,
	} {
		if got := pathConfigured([]byte(rc), bin); got != want {
			t.Errorf("%q: got %v", rc, got)
		}
	}
}

// The PATH line zvk writes must give back the bin dir exactly, whatever
// characters the path holds, when a real shell sources it.
func TestPathLineQuoting(t *testing.T) {
	dirs := []string{
		"/home/u/.zvk/bin",
		`/home/o'brien/.zvk/bin`,
		`/tmp/a "b" $HOME ` + "`id`" + ` \x/bin`,
		"/tmp/semi;colon/&amp/bin",
	}
	for _, sh := range []string{"sh", "bash", "zsh"} {
		exe, err := exec.LookPath(sh)
		if err != nil {
			continue
		}
		for _, dir := range dirs {
			script := "PATH=/usr/bin:/bin\nexport PATH=" + shQuote(dir) + `":$PATH"` + "\nprintf %s \"${PATH%%:/usr/bin:/bin}\""
			out, err := exec.Command(exe, "-c", script).Output()
			if err != nil || string(out) != dir {
				t.Errorf("%s: %q gave %q (%v)", sh, dir, out, err)
			}
		}
	}
	if fish, err := exec.LookPath("fish"); err == nil {
		for _, dir := range dirs {
			out, err := exec.Command(fish, "-c", "set -gx PATH "+fishQuote(dir)+" $PATH; printf %s $PATH[1]").Output()
			if err != nil || string(out) != dir {
				t.Errorf("fish: %q gave %q (%v)", dir, out, err)
			}
		}
	}
	if got := shQuote("/home/u/.zvk/bin"); got != `"/home/u/.zvk/bin"` {
		t.Errorf("ordinary path quoted as %s", got)
	}
	if got := fishQuote(`/a'b\c`); got != `'/a\'b\\c'` {
		t.Errorf("fishQuote = %s", got)
	}
}

// Re-running setup must find the line it wrote, even when the path needed
// quoting (pathConfigured alone looks for the raw path).
func TestSetupPathIdempotentWithQuotedPath(t *testing.T) {
	if isWindows() {
		t.Skip("rc files are POSIX only")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("ZVK_NO_MODIFY_PATH", "")
	bin := filepath.Join(home, `it's "here"`, "bin")
	for i := 0; i < 2; i++ {
		if err := setupPath(bin, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	rc := ".bashrc"
	if runtime.GOOS == "darwin" {
		rc = ".bash_profile"
	}
	data, _ := os.ReadFile(filepath.Join(home, rc))
	if n := strings.Count(string(data), "# Added by zvk"); n != 1 {
		t.Fatalf("added %d times:\n%s", n, data)
	}
}

func TestPathListContains(t *testing.T) {
	expand := func(s string) string { return strings.ReplaceAll(s, "%USERPROFILE%", `C:\Users\u`) }
	list := `C:\Windows;"C:\Program Files\x";%USERPROFILE%\.zvk\bin\;`
	for dir, want := range map[string]bool{
		`C:\Users\u\.zvk\bin`:     true,
		`c:\users\U\.ZVK\BIN`:     true,
		`C:\Program Files\x`:      true,
		`C:\Users\u\.zvk\bin-old`: false,
		`C:\Users\u\.zvk`:         false,
	} {
		if got := pathListContains(list, dir, expand); got != want {
			t.Errorf("%q: got %v", dir, got)
		}
	}
	if pathListContains("", `C:\x`, nil) {
		t.Error("empty PATH contains a dir")
	}
}

func TestInstallRequiresDigestAndSweepsStaleStaging(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ZVK_ROOT", root)
	t.Setenv("ZVK_NO_MODIFY_PATH", "1")
	tc := testToolchain()
	data := zipBytes(t, "tool", "helper")
	requests := 0
	oldClient := httpClient
	httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})}
	defer func() { httpClient = oldClient }()

	for _, sum := range []string{"", "abc", strings.Repeat("g", 64)} {
		tc.resolve = func(string, string) (toolAsset, error) {
			return toolAsset{version: "1.0", url: "https://unused.invalid/a.zip", filename: "a.zip", sha256: sum}, nil
		}
		if err := toolchainInstall(tc, "stable", "latest", io.Discard); err == nil || !strings.Contains(err.Error(), "sha256") {
			t.Fatalf("sha256 %q: %v", sum, err)
		}
	}
	if requests != 0 {
		t.Fatalf("downloaded %d times without a usable digest", requests)
	}

	putFile(t, filepath.Join(root, tc.name, ".install-123", "payload", "big"), "left by a crash")
	tc.resolve = func(string, string) (toolAsset, error) {
		return toolAsset{version: "1.0", url: "https://unused.invalid/a.zip", filename: "a.zip", sha256: strings.ToUpper(sha256Hex(data))}, nil
	}
	if err := toolchainInstall(tc, "stable", "latest", io.Discard); err != nil {
		t.Fatal(err)
	}
	if pathExists(filepath.Join(root, tc.name, ".install-123")) {
		t.Fatal("stale staging directory not removed")
	}
}

func TestServeDirectoryHidesDotfilesAndEscapes(t *testing.T) {
	dir := t.TempDir()
	putFile(t, filepath.Join(dir, "site", "index.html"), "hello")
	putFile(t, filepath.Join(dir, "site", ".env"), "SECRET=1")
	putFile(t, filepath.Join(dir, "site", ".git", "config"), "secret")
	putFile(t, filepath.Join(dir, "outside.txt"), "outside")
	symlinks := os.Symlink(filepath.Join(dir, "outside.txt"), filepath.Join(dir, "site", "escape.txt")) == nil

	root, err := os.OpenRoot(filepath.Join(dir, "site"))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	srv := httptest.NewServer(http.FileServerFS(hiddenDotfilesFS{root.FS()}))
	defer srv.Close()
	get := func(p string) (int, string) {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get("/index.html"); code != 200 || body != "hello" {
		t.Fatalf("index: %d %q", code, body)
	}
	for _, p := range []string{"/.env", "/.git/config", "/.git/"} {
		if code, _ := get(p); code != 404 {
			t.Errorf("%s: %d, want 404", p, code)
		}
	}
	if _, listing := get("/"); strings.Contains(listing, ".env") || strings.Contains(listing, ".git") {
		t.Errorf("listing shows dotfiles:\n%s", listing)
	}
	if symlinks {
		if code, body := get("/escape.txt"); code == 200 || strings.Contains(body, "outside") {
			t.Errorf("symlink out of the tree served: %d %q", code, body)
		}
	}

	if err := runServe([]string{"--once", dir}, io.Discard); err == nil || !strings.Contains(err.Error(), "--once") {
		t.Errorf("--once with a directory: %v", err)
	}
}

func TestReceiveRefusesDotfileNames(t *testing.T) {
	dest := t.TempDir()
	for _, name := range []string{"/.bash_profile", "/.ssh", "/x/.profile"} {
		target, _, err := receiveBody(dest, true, name, 7, strings.NewReader("payload"))
		if err != nil {
			t.Fatal(err)
		}
		if base := filepath.Base(target); strings.HasPrefix(base, ".") || filepath.Dir(target) != dest {
			t.Errorf("%s saved as %s", name, target)
		}
	}
}

func TestSmallInputValidation(t *testing.T) {
	if validateKeyName("work.pub") == nil || validateKeyName("WORK.PUB") == nil {
		t.Error("key name ending in .pub accepted")
	}
	if validateKeyName("work") != nil {
		t.Error("plain key name rejected")
	}
	if _, err := parsePositiveInt("99999999999999999999999"); err == nil {
		t.Error("overflowing integer accepted")
	}
	if err := runServe([]string{"--port", "99999", "--local", "."}, io.Discard); err == nil || !strings.Contains(err.Error(), "port") {
		t.Errorf("--port 99999: %v", err)
	}
	f := filepath.Join(t.TempDir(), "zvk")
	putFile(t, f, "x")
	if !sameFile(f, filepath.Join(filepath.Dir(f), ".", "zvk")) || sameFile(f, f+"2") {
		t.Error("sameFile")
	}
}

func TestMinisignTrustedComment(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	keyID := []byte("12345678")
	pubB64 := base64.StdEncoding.EncodeToString(append(append([]byte("Ed"), keyID...), pub...))
	data := []byte("tarball bytes")
	sign := func(comment string) []byte {
		digest := blake2b.Sum512(data)
		sig := ed25519.Sign(priv, digest[:])
		global := ed25519.Sign(priv, append(append([]byte{}, sig...), comment...))
		return []byte("untrusted comment: x\n" +
			base64.StdEncoding.EncodeToString(append(append([]byte("ED"), keyID...), sig...)) + "\n" +
			"trusted comment: " + comment + "\n" +
			base64.StdEncoding.EncodeToString(global) + "\n")
	}
	good := sign("timestamp:1\tfile:zig-a.tar.xz\thashed")
	if err := verifyMinisign(data, good, pubB64, "zig-a.tar.xz"); err != nil {
		t.Fatal(err)
	}
	if err := verifyMinisign(data, good, pubB64, "zig-b.tar.xz"); err == nil {
		t.Error("signature for another file accepted")
	}
	forged := bytes.Replace(good, []byte("file:zig-a.tar.xz"), []byte("file:zig-b.tar.xz"), 1)
	if err := verifyMinisign(data, forged, pubB64, "zig-b.tar.xz"); err == nil {
		t.Error("edited trusted comment accepted")
	}
	if err := verifyMinisign(data, bytes.Join(bytes.Split(good, []byte("\n"))[:2], []byte("\n")), pubB64, ""); err == nil {
		t.Error("minisig without trusted comment accepted")
	}
}

func TestHTMLToMarkdownAndSeries(t *testing.T) {
	in := `<html><head><title>x</title><style>h1{}</style></head><body><nav>menu</nav>
<h2 id="a">Language   Changes <a href="#a">§</a></h2><p>Use <code>@as</code>
 now.</p><ul><li>one</li><li>two</li></ul><pre><code>const x = 1;
    indented();</code></pre><script>alert(1)</script></body></html>`
	want := "## Language Changes\n\nUse `@as` now.\n\n- one\n- two\n\n```\nconst x = 1;\n    indented();\n```\n"
	if got := htmlToMarkdown(strings.NewReader(in)); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
	for v, want := range map[string]string{"0.17.1": "0.17", "0.17.0": "0.17", "0.18.0-dev.1295+1fb0e6330": "0.18-dev", "1.0": "1.0"} {
		if got := zigSeries(v); got != want {
			t.Errorf("zigSeries(%s) = %s, want %s", v, got, want)
		}
	}
}

func TestZigMirrorURLs(t *testing.T) {
	const f = "zig-x86_64-linux-0.18.0-dev.1452+1261d08ff.tar.xz"
	t.Setenv("ZVK_ZIG_MIRROR", "https://a.example/zig/, http://insecure.example ,https://b.example")
	got := zigMirrorURLs(f)
	want := []string{"https://a.example/zig/" + f + "?source=zvk", "https://b.example/" + f + "?source=zvk"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got %q", got)
	}
	if s := minisigURL(got[0]); s != "https://a.example/zig/"+f+".minisig?source=zvk" {
		t.Fatalf("minisig url %q", s)
	}
	if s := minisigURL("https://ziglang.org/builds/" + f); s != "https://ziglang.org/builds/"+f+".minisig" {
		t.Fatalf("official minisig url %q", s)
	}
	t.Setenv("ZVK_ZIG_MIRROR", "off")
	if got := zigMirrorURLs(f); len(got) != 0 {
		t.Fatalf("off still yields %q", got)
	}
}

func TestFetchAssetFallsBackPastBadMirrors(t *testing.T) {
	good := []byte("the real archive")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tampered/a.zip":
			w.Write([]byte("evil"))
		case "/badsig/a.zip", "/good/a.zip":
			w.Write(good)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	var srcs []string
	asset := toolAsset{
		url:     srv.URL + "/good/a.zip",
		sha256:  sha256Hex(good),
		mirrors: []string{srv.URL + "/missing/a.zip", srv.URL + "/tampered/a.zip", srv.URL + "/badsig/a.zip"},
		verify: func(_ []byte, src string, _ io.Writer) error {
			srcs = append(srcs, src)
			if strings.Contains(src, "badsig") {
				return errors.New("bad signature")
			}
			return nil
		},
	}
	got, err := fetchAsset(asset, "[t]", io.Discard)
	if err != nil || !bytes.Equal(got, good) {
		t.Fatalf("got %q, %v", got, err)
	}
	if len(srcs) != 2 || !strings.HasSuffix(srcs[1], "/good/a.zip") {
		t.Fatalf("verify sources %q", srcs)
	}
	asset.url = srv.URL + "/tampered/a.zip"
	asset.mirrors = nil
	if _, err := fetchAsset(asset, "[t]", io.Discard); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("tampered source accepted: %v", err)
	}
}

// A Node mirror is not trusted: it may serve the index and archives, but the
// checksums come from the dist (nodejs.org), so a mirror that tampers with an
// archive and its own SHASUMS256.txt alike is caught and skipped.
func TestNodeMirrorVerifiedAgainstDist(t *testing.T) {
	osArch, err := nodeOSArch()
	if err != nil {
		t.Skip(err)
	}
	ext := ".tar.gz"
	if isWindows() {
		ext = ".zip"
	}
	file := "node-v1.2.3-" + osArch + ext
	good, evil := []byte("the real archive"), []byte("evil")
	index := `[{"version":"v1.2.3","lts":"Test"}]`
	var distIndexHits int
	dist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			distIndexHits++
			w.Write([]byte(index))
		case "/v1.2.3/SHASUMS256.txt":
			fmt.Fprintf(w, "%s  %s\n", sha256Hex(good), file)
		case "/v1.2.3/" + file:
			w.Write(good)
		default:
			http.NotFound(w, r)
		}
	}))
	defer dist.Close()
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			w.Write([]byte(index))
		case "/v1.2.3/SHASUMS256.txt":
			fmt.Fprintf(w, "%s  %s\n", sha256Hex(evil), file)
		case "/v1.2.3/" + file:
			w.Write(evil)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mirror.Close()
	t.Setenv("ZVK_NODE_DIST", dist.URL)
	t.Setenv("ZVK_NODE_MIRROR", mirror.URL+"/")

	asset, err := resolveNodeAsset("", "lts")
	if err != nil {
		t.Fatal(err)
	}
	if asset.sha256 != sha256Hex(good) {
		t.Fatal("checksum taken from the mirror")
	}
	if distIndexHits != 0 {
		t.Fatal("index fetched from the dist although a mirror is set")
	}
	if len(asset.mirrors) != 1 || asset.mirrors[0] != mirror.URL+"/v1.2.3/"+file {
		t.Fatalf("mirrors = %q", asset.mirrors)
	}
	got, err := fetchAsset(asset, "[t]", io.Discard)
	if err != nil || !bytes.Equal(got, good) {
		t.Fatalf("got %q, %v", got, err)
	}

	// The dist unreachable: fail with a hint, never fall back to mirror checksums.
	t.Setenv("ZVK_NODE_DIST", mirror.URL+"/missing")
	if _, err := resolveNodeAsset("", "lts"); err == nil || !strings.Contains(err.Error(), "ZVK_NODE_DIST") {
		t.Fatalf("err = %v", err)
	}
}

func TestMirrorPresetKeepsUserSettings(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "env")
	os.WriteFile(envFile, []byte("GOPROXY=https://corp.example\n"), 0o644)
	t.Setenv("GOENV", envFile)
	t.Setenv("ZVK_MIRROR", "CN")
	t.Setenv("ZVK_NODE_MIRROR", "https://mine.example/node")
	for _, k := range []string{"GOPROXY", "GOSUMDB", "ZVK_GO_SITE", "ZVK_ZIG_MIRROR"} {
		t.Setenv(k, "")
	}
	applyMirrorPreset()
	for k, want := range map[string]string{
		"GOPROXY":         "", // set with `go env -w`: left to the go command
		"GOSUMDB":         "sum.golang.google.cn",
		"ZVK_GO_SITE":     "https://golang.google.cn",
		"ZVK_NODE_MIRROR": "https://mine.example/node",
	} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if !strings.HasPrefix(os.Getenv("ZVK_ZIG_MIRROR"), "https://") {
		t.Errorf("zig mirror not preset: %q", os.Getenv("ZVK_ZIG_MIRROR"))
	}
}

// The root package must not import the fetch implementation: that would put
// tls-client and its forks back into every `go install` of zvk.
func TestRootPackageDoesNotImportFetchDeps(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range af.Imports {
			if p := strings.Trim(imp.Path.Value, `"`); strings.Contains(p, "bogdanfinn") || strings.HasSuffix(p, "/internal/fetch") {
				t.Errorf("%s imports %s", f, p)
			}
		}
	}
}
