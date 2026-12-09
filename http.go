package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// stallTimeout bounds how long a download may go without receiving any data.
// There is deliberately no total deadline: a 100 MB toolchain on a slow link
// can take far longer than any fixed budget, while a dead connection is caught
// by the stall check instead.
var stallTimeout = 60 * time.Second

// httpClient has per-phase timeouts (connect, TLS, response headers) rather
// than a total one; the body is guarded by stallTimeout in download.
var httpClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{Transport: t}
}()

var errStalled = errors.New("download stalled")

// downloadToMemory fetches url into memory. The User-Agent identifies the tool
// so GitHub's API returns JSON instead of HTML.
func downloadToMemory(url string) ([]byte, error) {
	return download(url, "", nil)
}

// downloadWithProgress is downloadToMemory for large files: when stdout is a
// terminal it shows a single self-updating progress line prefixed with tag.
func downloadWithProgress(url, tag string, stdout io.Writer) ([]byte, error) {
	return download(url, tag, stdout)
}

func download(url, tag string, stdout io.Writer) ([]byte, error) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "zvk/"+zvkVersion)
	req.Header.Set("Accept", "application/octet-stream, application/json, */*")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("http %s: %s", url, resp.Status)
	}

	stall := time.AfterFunc(stallTimeout, func() { cancel(errStalled) })
	defer stall.Stop()
	p := newProgress(tag, stdout, resp.ContentLength)
	var buf bytes.Buffer
	if n := resp.ContentLength; n > 0 {
		buf.Grow(int(min(n, 512<<20))) // a hint only: a lying server must not force a huge allocation
	}
	chunk := make([]byte, 256<<10)
	for {
		n, err := resp.Body.Read(chunk)
		if n > 0 {
			stall.Reset(stallTimeout)
			buf.Write(chunk[:n])
			p.update(buf.Len())
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			p.abort()
			if errors.Is(context.Cause(ctx), errStalled) {
				return nil, fmt.Errorf("%s: no data received for %v", url, stallTimeout)
			}
			return nil, err
		}
	}
	p.finish()
	return buf.Bytes(), nil
}

// progress renders "<tag> downloading  42% (40/96 MB)" in place on a
// terminal. It is silent when output is not a terminal (logs, CI, tests).
type progress struct {
	tag   string
	w     io.Writer
	total int64
	last  time.Time
	shown bool
}

func newProgress(tag string, w io.Writer, total int64) *progress {
	f, ok := w.(*os.File)
	if !ok || total <= 0 {
		return &progress{}
	}
	if info, err := f.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return &progress{}
	}
	return &progress{tag: tag, w: w, total: total}
}

func (p *progress) update(n int) {
	if p.w == nil || time.Since(p.last) < 200*time.Millisecond {
		return
	}
	p.last = time.Now()
	p.shown = true
	fmt.Fprintf(p.w, "\r%s downloading %3d%% (%d/%d MB)", p.tag, min(int64(n)*100/p.total, 100), n>>20, p.total>>20)
}

func (p *progress) finish() {
	if p.shown {
		fmt.Fprintf(p.w, "\r%s downloading 100%% (%d/%d MB)\n", p.tag, p.total>>20, p.total>>20)
	}
}

func (p *progress) abort() {
	if p.shown {
		fmt.Fprintln(p.w)
	}
}
