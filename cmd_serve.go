package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// serve — share a file or directory over HTTP.
//
// The intended workflow: an assistant generates an HTML report, then runs
// `zvk serve report.html` so it opens in a browser — the user's, or a
// colleague's on the same network. It's a plain net/http static file server
// (zero new dependencies), binding all interfaces by default and printing both
// a localhost and a LAN URL (the LAN IP via the same primaryIPv4 used by
// vminit).
//
// Single-file mode (path is a file) serves ONLY that file at every path, so
// sibling files in its directory are not exposed on the LAN. Directory mode
// serves the tree with the standard FileServer (directory listings included).
//
// The reverse direction is `--receive <dest>`: instead of serving files out,
// stream each incoming POST/PUT body to disk — a single file (last write wins),
// or, when dest is a directory, one file per request named from the request URL
// (sanitized to a single path component, so a client can't write outside dest).
//
// Every URL starts with a random access token (/<token>/report.html), and a
// request without it gets a 404: the port is reachable from the LAN, and even on
// localhost any web page the user visits could POST to a receive server.
// --no-token turns this off.
//
// serve blocks until Ctrl-C (or, with --once, until the first file is
// served/received), so an assistant runs it in the background and reads the
// printed URL.
// ============================================================================

const serveUsage = `Usage:
  zvk serve [options] [path]

Serve a file or directory over HTTP so a generated report can be opened in a
browser — yours, or a colleague's on the same network. By default it binds all
interfaces and prints both a localhost and a LAN URL. URLs start with a random
access token; requests without it are refused.

Options:
  -p, --port <n>      Port (default 8000; falls back to a random free port if taken)
      --local         Bind 127.0.0.1 only (do not expose on the LAN)
  -b, --bind <ip>     Bind a specific address (overrides --local)
  -r, --receive <dest>  Receive mode: save each POST/PUT body to dest instead of
                        serving files. If dest is (or ends with) a directory,
                        each request lands in its own file named from the URL.
      --max-bytes <n> Maximum upload bytes (default 1073741824; 0 = unlimited)
      --once          Exit after the first successful file transfer
      --no-token      No access token: anyone who can reach the port gets in
  -q, --quiet         Don't log each request
  -h, --help          Show this help

[path] defaults to the current directory. If it's a file, only that file is
served (siblings stay private) and the printed URL points straight at it.
[path] is not used in --receive mode (dest comes from the flag).

Examples:
  zvk serve report.html              # share one report on the LAN
  zvk serve ./site --port 9000       # serve a directory on a fixed port
  zvk serve --local report.html      # localhost only
  zvk serve --receive out.bin --once # catch one uploaded body into out.bin
  zvk serve --receive ./inbox/       # save every POST/PUT into ./inbox/
`

type serveOptions struct {
	path     string
	port     int
	local    bool
	bind     string
	once     bool
	quiet    bool
	maxBytes int64
	receive  string // destination for receive mode; "" means serve mode
	noToken  bool
}

func runServe(args []string, stdout io.Writer) error {
	opts, showHelp, err := parseServeArgs(args)
	if err != nil {
		return err
	}
	if showHelp {
		fmt.Fprint(stdout, serveUsage)
		return nil
	}
	return doServe(opts, stdout)
}

func parseServeArgs(args []string) (opts serveOptions, showHelp bool, err error) {
	opts.port = 8000
	opts.maxBytes = 1 << 30
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, inlineVal, hasInline := a, "", false
		if len(a) > 2 && a[:2] == "--" {
			if eq := strings.IndexByte(a, '='); eq >= 0 {
				name, inlineVal, hasInline = a[:eq], a[eq+1:], true
			}
		}
		needValue := func() (string, error) {
			if hasInline {
				return inlineVal, nil
			}
			if i+1 >= len(args) {
				return "", usageErrorf("serve: %s needs a value", name)
			}
			i++
			return args[i], nil
		}
		switch name {
		case "-p", "--port":
			var v string
			if v, err = needValue(); err != nil {
				return
			}
			n, perr := parsePositiveInt(v)
			if perr == nil && n > 65535 {
				perr = fmt.Errorf("not a TCP port (0-65535)")
			}
			if perr != nil {
				err = usageErrorf("serve: --port %q: %v", v, perr)
				return
			}
			opts.port = n
		case "-b", "--bind":
			if opts.bind, err = needValue(); err != nil {
				return
			}
		case "-r", "--receive":
			if opts.receive, err = needValue(); err != nil {
				return
			}
		case "--max-bytes":
			v, e := needValue()
			if e != nil {
				err = e
				return
			}
			opts.maxBytes, e = strconv.ParseInt(v, 10, 64)
			if e != nil || opts.maxBytes < 0 {
				err = usageErrorf("serve: --max-bytes must be a non-negative integer")
				return
			}
		case "--local":
			opts.local = true
		case "--once":
			opts.once = true
		case "--no-token":
			opts.noToken = true
		case "-q", "--quiet":
			opts.quiet = true
		case "-h", "--help":
			showHelp = true
		default:
			if len(a) > 0 && a[0] == '-' && a != "-" {
				err = usageErrorf("serve: unknown flag '%s'", a)
				return
			}
			if opts.path != "" {
				err = usageErrorf("serve: unexpected extra argument '%s'", a)
				return
			}
			opts.path = a
		}
	}
	return
}

func doServe(opts serveOptions, stdout io.Writer) error {
	if opts.receive != "" {
		return doReceive(opts, stdout)
	}

	target := opts.path
	if target == "" {
		target = "."
	}
	info, err := os.Stat(target)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	serveDir, indexFile := target, ""
	if !info.IsDir() {
		serveDir = filepath.Dir(target)
		indexFile = filepath.Base(target)
	}
	if indexFile == "" && opts.once {
		// One page is many requests (HTML, CSS, images), so "the first
		// transfer" would stop the server before the page finished loading.
		return usageErrorf("serve: --once needs a single file, not a directory")
	}
	absDir, err := filepath.Abs(serveDir)
	if err != nil {
		return err
	}

	token, err := serveToken(opts)
	if err != nil {
		return err
	}
	host := serveHost(opts)
	ln, port, err := serveListen(host, opts.port)
	if err != nil {
		return fmt.Errorf("serve: listen: %w", err)
	}

	served := target
	if indexFile != "" {
		served, _ = filepath.Abs(target)
	}
	printServeURLs(stdout, host, port, token, indexFile, served)

	// Single-file mode serves that one file at every path, keeping siblings
	// private. Directory mode uses the standard tree server.
	var handler http.Handler
	if indexFile != "" {
		full := filepath.Join(absDir, indexFile)
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeFile(w, r, full)
		})
	} else {
		// os.Root confines the tree: a symlink pointing outside it is not
		// followed. Dotfiles (.git, .env, .ssh…) are neither served nor listed.
		dirRoot, err := os.OpenRoot(absDir)
		if err != nil {
			return err
		}
		defer dirRoot.Close()
		handler = http.FileServerFS(hiddenDotfilesFS{dirRoot.FS()})
	}

	srv := newTransferServer()
	stop, stopped := serverStop(srv)

	srv.Handler = requireToken(token, opts.quiet, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w = stallWriter{w, http.NewResponseController(w)}
		if !opts.quiet {
			fmt.Fprintf(os.Stderr, "[zvk serve] %s %s %s\n", r.RemoteAddr, r.Method, r.URL.Path)
		}
		if !opts.once {
			handler.ServeHTTP(w, r)
			return
		}
		result := &transferResponse{ResponseWriter: w}
		handler.ServeHTTP(result, r)
		if r.Method == http.MethodGet && result.complete() {
			stop()
		}
	}))

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("serve: %w", err)
	}
	<-stopped
	return nil
}

// serveHost resolves the bind address from the flags: all interfaces by
// default, loopback with --local, or whatever --bind names (which wins).
func serveHost(opts serveOptions) string {
	host := "0.0.0.0"
	if opts.local {
		host = "127.0.0.1"
	}
	if opts.bind != "" {
		host = opts.bind
	}
	return host
}

// doReceive is the reverse of serving: each POST/PUT request body is streamed to
// disk. dest is a single file (each request overwrites it) unless it is — or
// ends with — a directory, in which case every request lands in its own file
// named from the request URL. Other methods return 405 with an Allow header.
func doReceive(opts serveOptions, stdout io.Writer) error {
	if opts.path != "" {
		return usageErrorf("serve: --receive takes the destination as its value; don't also pass a positional path")
	}
	dest := opts.receive
	dirMode := strings.HasSuffix(dest, "/") || strings.HasSuffix(dest, string(os.PathSeparator))
	if info, err := os.Stat(dest); err == nil && info.IsDir() {
		dirMode = true
	}
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return err
	}
	mkDir := absDest
	if !dirMode {
		mkDir = filepath.Dir(absDest)
	}
	if err := os.MkdirAll(mkDir, 0o755); err != nil {
		return fmt.Errorf("serve: %w", err)
	}

	token, err := serveToken(opts)
	if err != nil {
		return err
	}
	host := serveHost(opts)
	ln, port, err := serveListen(host, opts.port)
	if err != nil {
		return fmt.Errorf("serve: listen: %w", err)
	}
	printReceiveURLs(stdout, host, port, token, absDest, dirMode)

	srv := newTransferServer()
	stop, stopped := serverStop(srv)

	srv.Handler = requireToken(token, opts.quiet, newReceiveHandler(opts, absDest, dirMode, stop))

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("serve: %w", err)
	}
	<-stopped
	return nil
}

// newReceiveHandler admits only one in-flight upload in once mode. Failed
// uploads release admission so a client can retry; successful ones close it.
func newReceiveHandler(opts serveOptions, dest string, dirMode bool, stop func()) http.Handler {
	var mu sync.Mutex
	seq := 0
	busy, done := false, false
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost && r.Method != http.MethodPut {
			w.Header().Set("Allow", "POST, PUT")
			http.Error(w, "receive mode requires POST or PUT", http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		if opts.once && (busy || done) {
			mu.Unlock()
			http.Error(w, "a transfer is already in progress or complete", http.StatusConflict)
			return
		}
		busy = true
		seq++
		n := seq
		mu.Unlock()
		success := false
		defer func() {
			mu.Lock()
			busy = false
			if success {
				done = true
			}
			mu.Unlock()
		}()
		if !opts.quiet {
			fmt.Fprintf(os.Stderr, "[zvk serve] %s %s %s\n", r.RemoteAddr, r.Method, r.URL.Path)
		}
		var limited io.ReadCloser = r.Body
		if opts.maxBytes > 0 {
			limited = http.MaxBytesReader(w, r.Body, opts.maxBytes)
		}
		defer limited.Close()
		body := stallReader{limited, http.NewResponseController(w)}
		target, written, err := receiveBody(dest, dirMode, r.URL.Path, n, body)
		if err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				http.Error(w, "upload exceeds --max-bytes", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "save failed", http.StatusInternalServerError)
			}
			fmt.Fprintf(os.Stderr, "[zvk serve] save error: %v\n", err)
			return
		}
		success = true
		if !opts.quiet {
			fmt.Fprintf(os.Stderr, "[zvk serve] received %d bytes -> %s\n", written, target)
		}
		fmt.Fprintf(w, "saved %d bytes to %s\n", written, filepath.Base(target))
		if opts.once {
			stop()
		}
	})
}

// receiveBody stages the complete body under an unpredictable private name.
// Directory mode publishes using an exclusive hard link, so even another server
// cannot overwrite a colliding name. Single-file mode intentionally replaces it.
func receiveBody(dest string, dirMode bool, urlPath string, seq int, body io.Reader) (string, int64, error) {
	dir := dest
	if !dirMode {
		dir = filepath.Dir(dest)
	}
	f, err := os.CreateTemp(dir, ".zvk-upload-*")
	if err != nil {
		return "", 0, err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	n, err := io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", n, err
	}
	if !dirMode {
		return dest, n, os.Rename(tmp, dest)
	}
	base := path.Base(urlPath)
	// No dotfile names: in a home directory, a new .bash_profile or .ssh-like
	// file would hand a LAN client code execution or access.
	if validateName("upload name", base) != nil || strings.HasPrefix(base, ".") {
		base = fmt.Sprintf("body-%03d", seq)
	}
	ext := filepath.Ext(base)
	for i := 0; ; i++ {
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s-%03d%s", strings.TrimSuffix(base, ext), i, ext)
		}
		target := filepath.Join(dir, name)
		if err := os.Link(tmp, target); err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", n, err
		}
		return target, n, nil
	}
}

// serveListen binds host:port, falling back to an OS-assigned free port when a
// requested fixed port is already taken.
func serveListen(host string, port int) (net.Listener, int, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", host, port))
	if err != nil && port != 0 {
		ln, err = net.Listen("tcp", host+":0")
	}
	if err != nil {
		return nil, 0, err
	}
	return ln, ln.Addr().(*net.TCPAddr).Port, nil
}

func printServeURLs(w io.Writer, host string, port int, token, indexFile, served string) {
	suffix := tokenPrefix(token) + "/" + url.PathEscape(indexFile)
	fmt.Fprintf(w, "[zvk serve] serving %s\n", served)
	fmt.Fprintf(w, "[zvk serve] local:  http://127.0.0.1:%d%s\n", port, suffix)
	if host != "127.0.0.1" {
		if ip, err := primaryIPv4(); err == nil && ip != "" {
			fmt.Fprintf(w, "[zvk serve] LAN:    http://%s:%d%s\n", ip, port, suffix)
		}
		fmt.Fprintf(w, "[zvk serve] exposed on the LAN (bind %s) to anyone with the URL; press Ctrl-C to stop\n", host)
	} else {
		fmt.Fprintf(w, "[zvk serve] localhost only; press Ctrl-C to stop\n")
	}
}

// printReceiveURLs announces a receive-mode server and a ready-to-paste curl.
func printReceiveURLs(w io.Writer, host string, port int, token, dest string, dirMode bool) {
	kind := "file"
	if dirMode {
		kind = "dir"
	}
	prefix := tokenPrefix(token)
	fmt.Fprintf(w, "[zvk serve] receive mode -> %s (%s)\n", dest, kind)
	fmt.Fprintf(w, "[zvk serve] local:  http://127.0.0.1:%d%s/\n", port, prefix)
	if host != "127.0.0.1" {
		if ip, err := primaryIPv4(); err == nil && ip != "" {
			fmt.Fprintf(w, "[zvk serve] LAN:    http://%s:%d%s/\n", ip, port, prefix)
		}
		fmt.Fprintf(w, "[zvk serve] accepting POST/PUT uploads on the LAN (bind %s); press Ctrl-C to stop\n", host)
	} else {
		fmt.Fprintln(w, "[zvk serve] accepting POST/PUT uploads on localhost; press Ctrl-C to stop")
	}
	example := host
	if host == "0.0.0.0" {
		example = "127.0.0.1"
	}
	fmt.Fprintf(w, "[zvk serve] e.g. curl -X POST --data-binary @file http://%s:%d%s/name\n", example, port, prefix)
}

// serveToken returns a fresh access token, or "" with --no-token.
func serveToken(opts serveOptions) (string, error) {
	if opts.noToken {
		return "", nil
	}
	b := make([]byte, 15) // 120 bits
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return strings.ToLower(base32.StdEncoding.EncodeToString(b)), nil
}

func tokenPrefix(token string) string {
	if token == "" {
		return ""
	}
	return "/" + token
}

// requireToken admits only requests whose first path segment is the token and
// hands them on with that segment removed, so the rest of the server never
// sees it. Anything else gets a plain 404, which reveals nothing. Responses
// carry no-referrer, so a served page linking elsewhere doesn't leak the URL.
func requireToken(token string, quiet bool, h http.Handler) http.Handler {
	if token == "" {
		return h
	}
	prefix := "/" + token
	inner := http.StripPrefix(prefix, h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		first, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if subtle.ConstantTimeCompare([]byte(first), []byte(token)) != 1 {
			if !quiet {
				fmt.Fprintf(os.Stderr, "[zvk serve] %s %s refused (no access token)\n", r.RemoteAddr, r.Method)
			}
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == prefix {
			// Relative links in a directory listing need the trailing slash.
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				http.Redirect(w, r, prefix+"/", http.StatusMovedPermanently)
				return
			}
			r2 := *r
			u := *r.URL
			u.Path, u.RawPath = prefix+"/", ""
			r2.URL = &u
			r = &r2
		}
		inner.ServeHTTP(w, r)
	})
}

// serverStop waits for active handlers to flush responses before the CLI exits.
func serverStop(srv *http.Server) (func(), <-chan struct{}) {
	var once sync.Once
	done := make(chan struct{})
	stop := func() {
		once.Do(func() {
			go func() {
				defer close(done)
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := srv.Shutdown(ctx); err != nil {
					srv.Close()
				}
			}()
		})
	}
	return stop, done
}

type transferResponse struct {
	http.ResponseWriter
	status     int
	writeError error
}

func (w *transferResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *transferResponse) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
func (w *transferResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		w.writeError = err
	}
	return n, err
}
func (w *transferResponse) successful() bool {
	return (w.status == http.StatusOK || w.status == http.StatusPartialContent) && w.writeError == nil
}

// complete reports a whole-file download: a 206 is one range of it (PDF and
// video viewers fetch in ranges), so it does not end a --once session.
func (w *transferResponse) complete() bool {
	return w.status == http.StatusOK && w.writeError == nil
}

// newTransferServer has no total read/write deadline: a 1 GiB upload or
// download over a slow link legitimately takes longer than any fixed budget.
// Headers must still arrive promptly, idle keep-alive connections are reaped,
// and each request body read is guarded by stallReader.
func newTransferServer() *http.Server {
	return &http.Server{ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute}
}

// stallReader extends the connection's read deadline on every read, so a
// client that stops sending mid-upload is cut off after stallTimeout instead
// of holding the server forever.
type stallReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (s stallReader) Read(p []byte) (int, error) {
	s.rc.SetReadDeadline(time.Now().Add(stallTimeout))
	return s.r.Read(p)
}

// stallWriter extends the connection's write deadline on every write, so a
// client that stops reading mid-download is dropped after stallTimeout instead
// of holding a connection (and a --once server) forever.
type stallWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
}

func (s stallWriter) Write(p []byte) (int, error) {
	s.rc.SetWriteDeadline(time.Now().Add(stallTimeout))
	return s.ResponseWriter.Write(p)
}

func (s stallWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// hiddenDotfilesFS hides every path with a dot-prefixed segment and filters
// such entries out of directory listings.
type hiddenDotfilesFS struct{ fsys fs.FS }

func (h hiddenDotfilesFS) Open(name string) (fs.File, error) {
	for _, seg := range strings.Split(name, "/") {
		if strings.HasPrefix(seg, ".") && seg != "." {
			return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
		}
	}
	f, err := h.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	if d, ok := f.(fs.ReadDirFile); ok {
		return hiddenDotfilesDir{d}, nil
	}
	return f, nil
}

type hiddenDotfilesDir struct{ fs.ReadDirFile }

func (d hiddenDotfilesDir) ReadDir(n int) ([]fs.DirEntry, error) {
	entries, err := d.ReadDirFile.ReadDir(n)
	kept := entries[:0]
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			kept = append(kept, e)
		}
	}
	return kept, err
}
