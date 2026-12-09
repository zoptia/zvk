// Package fetch implements `zvk fetch`: single HTTP requests with a browser's
// TLS and HTTP/2 fingerprint. It lives in its own package, built into the
// separate zvk-fetch binary, because its dependencies (tls-client, utls, quic,
// brotli, klauspost/compress) are ~4x the source of the rest of zvk. A plain
// `go install` of zvk never downloads or compiles them; zvk builds zvk-fetch
// on first use instead (see the root package's runFetch).
package fetch

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

// ============================================================================
// fetch — issue HTTP requests with browser TLS and HTTP/2 fingerprints.
// Matching a browser's transport and headers can improve compatibility with
// some sites; it does not execute JavaScript or guarantee access.
//
// The default follows profiles.DefaultClientProfile in the linked tls-client
// release. Chrome User-Agent and Client Hints derive from the selected profile,
// so dependency updates cannot leave a stale, independently pinned version.
// --list-profiles prints the resolved default; --profile selects an explicit
// upstream profile, including PSK variants.
//
// This is a single-shot client (no proxy server, no daemon): it fits the
// "self-contained single binary" model — the TLS-Client library is linked in,
// not downloaded or run as a sidecar.
// ============================================================================

const fetchUsage = `Usage:
  zvk fetch [options] <url>

Issue an HTTP request impersonating a real browser's TLS/HTTP2 fingerprint.
The default follows tls-client's Chrome profile (see --list-profiles for its
version). Browser fingerprints can improve compatibility; access is not guaranteed.

Options:
  -X, --method <M>      HTTP method (default GET, or POST when --data is set)
  -H, --header <k: v>   Add/override a request header (repeatable)
  -d, --data <body>     Request body; @file reads the body from a file
  -A, --user-agent <s>  Override the User-Agent header
  -p, --profile <name>  Client profile to impersonate (default: tls-client Chrome)
  -o, --output <file>   Write the body to <file> instead of stdout
  -i, --include         Print the status line and response headers before body
  -I, --head            Issue a HEAD request and print headers only
      --proxy <url>     Route through proxy (http://user:pass@host:port)
      --timeout <sec>   Request timeout in seconds (default 30)
  -k, --insecure        Skip TLS certificate verification
      --no-follow       Do not follow redirects
      --http1           Force HTTP/1.1
  -f, --fail            Exit non-zero on HTTP status >= 400
  -s, --silent          Suppress the stderr progress/status line
      --list-profiles   List available client profiles and exit
  -h, --help            Show this help

Examples:
  zvk fetch https://example.com
  zvk fetch -i https://api.github.com/repos/zoptia/zvk
  zvk fetch -X POST -H 'Content-Type: application/json' -d '{"a":1}' https://httpbin.org/post
  zvk fetch --profile chrome_152 https://tls.peet.ws/api/all
`

// fetchOptions holds the parsed command line for a single request.
type fetchOptions struct {
	url        string
	method     string
	headers    []string // raw "Key: value" entries, applied in order
	data       string
	hasData    bool
	userAgent  string
	profile    string
	output     string
	include    bool
	head       bool
	proxy      string
	timeoutSec int
	insecure   bool
	noFollow   bool
	http1      bool
	fail       bool
	silent     bool
}

// UsageError marks a command-line mistake (exit status 2), as opposed to a
// failed request (exit status 1).
type UsageError struct{ msg string }

func (e *UsageError) Error() string { return e.msg }

func usageErrorf(format string, args ...any) error {
	return &UsageError{msg: fmt.Sprintf(format, args...)}
}

// Run executes `zvk fetch` with the given arguments.
func Run(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stdout, fetchUsage)
		return nil
	}
	opts, listProfiles, showHelp, err := parseFetchArgs(args)
	if err != nil {
		return err
	}
	if showHelp {
		fmt.Fprint(stdout, fetchUsage)
		return nil
	}
	if listProfiles {
		printFetchProfiles(stdout)
		return nil
	}
	if opts.url == "" {
		return usageErrorf("fetch: missing <url> (see `zvk fetch --help`)")
	}
	return doFetch(opts, stdout)
}

// parseFetchArgs is a hand-rolled parser (matching the rest of the codebase's
// switch-based CLI handling) supporting `--flag=value`, `--flag value`, short
// flags, and bare boolean flags. The first non-flag argument is the URL.
func parseFetchArgs(args []string) (opts fetchOptions, listProfiles, showHelp bool, err error) {
	opts.method = ""
	opts.timeoutSec = 30

	// takeValue resolves the value for a flag: either the "=..." suffix already
	// split off, or the following argument.
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, inlineVal, hasInline := a, "", false
		if strings.HasPrefix(a, "--") {
			if eq := strings.IndexByte(a, '='); eq >= 0 {
				name, inlineVal, hasInline = a[:eq], a[eq+1:], true
			}
		}
		needValue := func() (string, error) {
			if hasInline {
				return inlineVal, nil
			}
			if i+1 >= len(args) {
				return "", usageErrorf("fetch: %s needs a value", name)
			}
			i++
			return args[i], nil
		}

		switch name {
		case "-X", "--method":
			if opts.method, err = needValue(); err != nil {
				return
			}
		case "-H", "--header":
			var v string
			if v, err = needValue(); err != nil {
				return
			}
			opts.headers = append(opts.headers, v)
		case "-d", "--data":
			if opts.data, err = needValue(); err != nil {
				return
			}
			opts.hasData = true
		case "-A", "--user-agent":
			if opts.userAgent, err = needValue(); err != nil {
				return
			}
		case "-p", "--profile":
			if opts.profile, err = needValue(); err != nil {
				return
			}
		case "-o", "--output":
			if opts.output, err = needValue(); err != nil {
				return
			}
		case "--proxy":
			if opts.proxy, err = needValue(); err != nil {
				return
			}
		case "--timeout":
			var v string
			if v, err = needValue(); err != nil {
				return
			}
			n, perr := parsePositiveInt(v)
			if perr != nil {
				err = usageErrorf("fetch: --timeout %q: %v", v, perr)
				return
			}
			opts.timeoutSec = n
		case "-i", "--include":
			opts.include = true
		case "-I", "--head":
			opts.head = true
		case "-k", "--insecure":
			opts.insecure = true
		case "--no-follow":
			opts.noFollow = true
		case "--http1":
			opts.http1 = true
		case "-f", "--fail":
			opts.fail = true
		case "-s", "--silent":
			opts.silent = true
		case "--list-profiles":
			listProfiles = true
		case "-h", "--help":
			showHelp = true
		default:
			if strings.HasPrefix(a, "-") && a != "-" {
				err = usageErrorf("fetch: unknown flag '%s'", a)
				return
			}
			if opts.url != "" {
				err = usageErrorf("fetch: unexpected extra argument '%s'", a)
				return
			}
			opts.url = a
		}
	}
	return
}

func doFetch(opts fetchOptions, stdout io.Writer) error {
	profile, ok := resolveProfile(opts.profile)
	if !ok {
		return usageErrorf("fetch: unknown profile '%s' (see `zvk fetch --list-profiles`)", opts.profile)
	}

	clientOpts := []tls_client.HttpClientOption{
		tls_client.WithClientProfile(profile),
		tls_client.WithTimeoutSeconds(opts.timeoutSec),
		tls_client.WithCookieJar(tls_client.NewCookieJar()),
	}
	if opts.noFollow {
		clientOpts = append(clientOpts, tls_client.WithNotFollowRedirects())
	}
	if opts.insecure {
		clientOpts = append(clientOpts, tls_client.WithInsecureSkipVerify())
	}
	if opts.http1 {
		clientOpts = append(clientOpts, tls_client.WithForceHttp1())
	}
	if opts.proxy != "" {
		clientOpts = append(clientOpts, tls_client.WithProxyUrl(opts.proxy))
	}

	client, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), clientOpts...)
	if err != nil {
		return fmt.Errorf("fetch: build client: %w", err)
	}

	method := opts.method
	if method == "" {
		switch {
		case opts.head:
			method = fhttp.MethodHead
		case opts.hasData:
			method = fhttp.MethodPost
		default:
			method = fhttp.MethodGet
		}
	}
	method = strings.ToUpper(method)

	var body io.Reader
	if opts.hasData {
		payload, err := resolveData(opts.data)
		if err != nil {
			return fmt.Errorf("fetch: --data: %w", err)
		}
		body = strings.NewReader(payload)
	}

	req, err := fhttp.NewRequest(method, opts.url, body)
	if err != nil {
		return fmt.Errorf("fetch: bad request: %w", err)
	}
	req.Header = buildFetchHeaders(opts)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch: %s %s: %w", method, opts.url, err)
	}
	defer resp.Body.Close()

	if !opts.silent {
		fmt.Fprintf(os.Stderr, "[zvk fetch] %s %s -> %s (profile %s)\n",
			method, opts.url, resp.Status, profileLabel(opts.profile))
	}

	out := stdout
	var tmp *os.File
	if opts.output != "" {
		// Stage next to the destination and rename on success, so a failed or
		// interrupted transfer never leaves a truncated <file> behind.
		dir, base := filepath.Split(opts.output)
		if dir == "" {
			dir = "."
		}
		tmp, err = os.CreateTemp(dir, "."+base+".part-*")
		if err != nil {
			return fmt.Errorf("fetch: open %s: %w", opts.output, err)
		}
		defer func() {
			if tmp != nil {
				tmp.Close()
				os.Remove(tmp.Name())
			}
		}()
		out = tmp
	}

	if opts.include || opts.head {
		writeResponseHead(out, resp)
	}
	if !opts.head {
		if _, err := io.Copy(out, resp.Body); err != nil {
			return fmt.Errorf("fetch: read body: %w", err)
		}
	}

	if opts.fail && resp.StatusCode >= 400 {
		return fmt.Errorf("fetch: HTTP %s", resp.Status) // like curl -f: no output file
	}
	if tmp != nil {
		if err := tmp.Close(); err != nil {
			return fmt.Errorf("fetch: write %s: %w", opts.output, err)
		}
		if err := os.Rename(tmp.Name(), opts.output); err != nil {
			return fmt.Errorf("fetch: write %s: %w", opts.output, err)
		}
		tmp = nil
	}
	return nil
}

// writeResponseHead prints the status line and headers (in received order) the
// way curl -i / -I does.
func writeResponseHead(w io.Writer, resp *fhttp.Response) {
	fmt.Fprintf(w, "%s %s\n", resp.Proto, resp.Status)
	for _, k := range headerOrder(resp.Header) {
		for _, v := range resp.Header[k] {
			fmt.Fprintf(w, "%s: %s\n", k, v)
		}
	}
	fmt.Fprintln(w)
}

func headerOrder(h fhttp.Header) []string {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// resolveData returns the request body, reading from a file when the argument
// is "@path" (matching curl's convention).
func resolveData(arg string) (string, error) {
	if strings.HasPrefix(arg, "@") {
		data, err := os.ReadFile(arg[1:])
		if err != nil {
			return "", err
		}
		return string(data), nil
	}
	return arg, nil
}

func parsePositiveInt(s string) (int, error) {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("not a non-negative integer")
		}
		n = n*10 + int(c-'0')
		if n > 1<<30 {
			return 0, fmt.Errorf("too large")
		}
	}
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	return n, nil
}

// ----------------------------------------------------------------------------
// profiles
// ----------------------------------------------------------------------------

// resolveProfile maps a user-facing profile name to a ClientProfile. The empty
// string and convenience aliases map to the linked upstream default. Profile
// keys are matched case-insensitively, including mixed-case PSK suffixes.
func resolveProfile(name string) (profiles.ClientProfile, bool) {
	switch strings.ToLower(name) {
	case "", "chrome", "chrome-latest", "latest", "default":
		return profiles.DefaultClientProfile, true
	}
	if p, ok := profiles.MappedTLSClients[name]; ok {
		return p, true
	}
	for key, p := range profiles.MappedTLSClients {
		if strings.EqualFold(key, name) {
			return p, true
		}
	}
	return profiles.ClientProfile{}, false
}

func profileLabel(name string) string {
	if name == "" {
		name = "chrome-latest"
	}
	if p, ok := resolveProfile(name); ok {
		return p.GetClientHelloStr()
	}
	return name
}

func printFetchProfiles(stdout io.Writer) {
	keys := make([]string, 0, len(profiles.MappedTLSClients))
	for k := range profiles.MappedTLSClients {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(stdout, "Default profile: chrome-latest (%s; tls-client default)\n\n", profiles.DefaultClientProfile.GetClientHelloStr())
	fmt.Fprintln(stdout, "Available profiles (pass with --profile):")
	for _, k := range keys {
		fmt.Fprintf(stdout, "  %s\n", k)
	}
}

// ----------------------------------------------------------------------------
// headers
// ----------------------------------------------------------------------------

// buildFetchHeaders starts from a realistic Chrome header set (with an explicit
// header order, since order itself is fingerprinted) and applies the user's -H
// overrides on top. Accept-Encoding is deliberately omitted so fhttp negotiates
// gzip and transparently decompresses — the body reaches the caller as readable
// text rather than a compressed blob.
func buildFetchHeaders(opts fetchOptions) fhttp.Header {
	major := chromeMajorVersion(opts.profile)
	ua := opts.userAgent
	if ua == "" {
		ua = chromeUserAgent(major)
	}

	h := fhttp.Header{
		"sec-ch-ua":                 {chromeSecChUa(major)},
		"sec-ch-ua-mobile":          {"?0"},
		"sec-ch-ua-platform":        {chromePlatform()},
		"upgrade-insecure-requests": {"1"},
		"user-agent":                {ua},
		"accept":                    {"text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7"},
		"sec-fetch-site":            {"none"},
		"sec-fetch-mode":            {"navigate"},
		"sec-fetch-user":            {"?1"},
		"sec-fetch-dest":            {"document"},
		"accept-language":           {"en-US,en;q=0.9"},
		fhttp.HeaderOrderKey: {
			"sec-ch-ua", "sec-ch-ua-mobile", "sec-ch-ua-platform",
			"upgrade-insecure-requests", "user-agent", "accept",
			"sec-fetch-site", "sec-fetch-mode", "sec-fetch-user",
			"sec-fetch-dest", "accept-language",
		},
	}

	// Apply -H overrides. A header given as "Key:" (empty value) removes it,
	// matching curl's behaviour for suppressing a default header.
	for _, raw := range opts.headers {
		key, val, found := strings.Cut(raw, ":")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		lower := strings.ToLower(key)
		if val == "" {
			delete(h, lower)
			continue
		}
		h[lower] = []string{val}
	}
	return h
}

// chromeMajorVersion uses a Chrome profile's numeric major, ignoring variants
// such as _PSK. Non-Chrome transport profiles retain the default Chrome headers;
// callers can customize those separately with -A and -H.
func chromeMajorVersion(name string) int {
	p, ok := resolveProfile(name)
	if !ok || p.GetClientHelloId().Client != "Chrome" {
		p = profiles.DefaultClientProfile
	}
	version := p.GetClientHelloId().Version
	end := 0
	for end < len(version) && version[end] >= '0' && version[end] <= '9' {
		end++
	}
	major, _ := strconv.Atoi(version[:end])
	return major
}

// chromeUserAgent uses Chrome's reduced version format and the host OS.
func chromeUserAgent(major int) string {
	ver := strconv.Itoa(major) + ".0.0.0"
	switch runtime.GOOS {
	case "windows":
		return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + ver + " Safari/537.36"
	case "darwin":
		return "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + ver + " Safari/537.36"
	default:
		return "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + ver + " Safari/537.36"
	}
}

// chromeSecChUa follows Chromium's major-version-seeded GREASE brand and order.
// Reference: components/embedder_support/user_agent_utils.cc in chromium/src.
func chromeSecChUa(major int) string {
	chars := []string{" ", "(", ":", "-", ".", "/", ")", ";", "=", "?", "_"}
	greaseVersions := []string{"8", "99", "24"}
	grease := "Not" + chars[major%len(chars)] + "A" + chars[(major+1)%len(chars)] + "Brand"
	brands := []string{
		fmt.Sprintf(`"%s";v="%s"`, grease, greaseVersions[major%len(greaseVersions)]),
		fmt.Sprintf(`"Chromium";v="%d"`, major),
		fmt.Sprintf(`"Google Chrome";v="%d"`, major),
	}
	orders := [6][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	var ordered [3]string
	for i, position := range orders[major%len(orders)] {
		ordered[position] = brands[i]
	}
	return strings.Join(ordered[:], ", ")
}

func chromePlatform() string {
	switch runtime.GOOS {
	case "windows":
		return `"Windows"`
	case "darwin":
		return `"macOS"`
	default:
		return `"Linux"`
	}
}
