package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ulikunitz/xz"
)

// extractArchive dispatches on the source URL extension. All formats are
// decoded in-process: zip via stdlib `archive/zip`, tar via stdlib `archive/tar`
// stacked on `compress/gzip` (.tar.gz) or `github.com/ulikunitz/xz` (.tar.xz).
func extractArchive(archive []byte, dest string, strip int, sourceURL string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	switch {
	case strings.HasSuffix(sourceURL, ".zip"):
		return extractZip(archive, dest, strip)
	case strings.HasSuffix(sourceURL, ".tar.xz"):
		xr, err := xz.NewReader(bytes.NewReader(archive))
		if err != nil {
			return fmt.Errorf("xz decode: %w", err)
		}
		return extractTar(xr, dest, strip)
	case strings.HasSuffix(sourceURL, ".tar.gz"), strings.HasSuffix(sourceURL, ".tgz"):
		gr, err := gzip.NewReader(bytes.NewReader(archive))
		if err != nil {
			return fmt.Errorf("gzip decode: %w", err)
		}
		defer gr.Close()
		return extractTar(gr, dest, strip)
	}
	return fmt.Errorf("unknown archive format: %s", sourceURL)
}

// extractTar extracts a tar stream to `dest`, emulating `tar --strip-components`.
// Handles regular files, directories, symlinks, and hardlinks; other entry types
// (devices, fifos, xattr metadata) are skipped silently — the toolchains we
// install never contain them.
func extractTar(r io.Reader, dest string, strip int) error {
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	dirs := newDirCache(root)
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := stripComponents(hdr.Name, strip)
		if name == "" {
			continue
		}
		if !safeArchivePath(name) {
			return fmt.Errorf("refusing unsafe tar entry: %q", hdr.Name)
		}
		target := filepath.FromSlash(name)
		mode := os.FileMode(hdr.Mode) & 0o777

		switch hdr.Typeflag {
		case tar.TypeDir:
			// Force u+rwx so we can still write children even if the archived
			// directory was read-only.
			if err := root.MkdirAll(target, mode|0o700); err != nil {
				return err
			}
			dirs.made[target] = true
		case tar.TypeReg:
			if err := dirs.ensure(filepath.Dir(target)); err != nil {
				return err
			}
			if mode == 0 {
				mode = 0o644
			}
			f, err := root.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if !safeLinkTarget(name, hdr.Linkname) {
				return fmt.Errorf("unsafe symlink target: %q", hdr.Linkname)
			}
			if err := dirs.ensure(filepath.Dir(target)); err != nil {
				return err
			}
			_ = root.Remove(target)
			delete(dirs.made, target)
			if err := root.Symlink(filepath.FromSlash(hdr.Linkname), target); err != nil {
				return err
			}
		case tar.TypeLink:
			if err := dirs.ensure(filepath.Dir(target)); err != nil {
				return err
			}
			// Hardlink targets are archive-relative, so they need the same
			// strip applied.
			linkName := stripComponents(hdr.Linkname, strip)
			if !safeArchivePath(linkName) {
				return fmt.Errorf("unsafe hardlink target: %q", hdr.Linkname)
			}
			linkTarget := filepath.FromSlash(linkName)
			_ = root.Remove(target)
			delete(dirs.made, target)
			if err := root.Link(linkTarget, target); err != nil {
				return err
			}
		}
	}
	return nil
}

// extractZip extracts a zip archive in pure Go, emulating tar's strip_components.
//
// Zips are random-access, so files are written by a pool of workers. On Windows
// most of the cost of creating a file is fixed per-file latency (notably
// real-time antivirus scanning on close), and toolchain zips hold 15–25k files,
// so parallel writes are several times faster than a sequential loop. Every
// entry is validated, duplicate names are rejected and all directories are
// created before any file is written, so workers never race on the tree.
func extractZip(data []byte, dest string, strip int) error {
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}

	type job struct {
		f      *zip.File
		target string
	}
	var jobs []job
	seen := make(map[string]bool, len(zr.File))
	dirs := newDirCache(root)
	for _, f := range zr.File {
		name := strings.TrimSuffix(stripComponents(f.Name, strip), "/")
		if name == "" {
			continue
		}
		if !safeArchivePath(name) {
			return fmt.Errorf("refusing unsafe zip entry: %q", f.Name)
		}
		target := filepath.FromSlash(name)
		if f.FileInfo().IsDir() {
			if err := dirs.ensure(target); err != nil {
				return err
			}
			continue
		}
		if seen[name] {
			return fmt.Errorf("refusing duplicate zip entry: %q", f.Name)
		}
		seen[name] = true
		if err := dirs.ensure(filepath.Dir(target)); err != nil {
			return err
		}
		jobs = append(jobs, job{f, target})
	}

	workers := min(max(2*runtime.NumCPU(), 4), 16)
	var (
		next     atomic.Int64
		failed   atomic.Bool
		firstErr error
		errOnce  sync.Once
		wg       sync.WaitGroup
	)
	for range workers {
		wg.Go(func() {
			for !failed.Load() {
				i := int(next.Add(1)) - 1
				if i >= len(jobs) {
					return
				}
				if err := writeZipEntry(root, jobs[i].f, jobs[i].target); err != nil {
					errOnce.Do(func() { firstErr = err })
					failed.Store(true)
					return
				}
			}
		})
	}
	wg.Wait()
	return firstErr
}

func writeZipEntry(root *os.Root, f *zip.File, target string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	mode := f.Mode().Perm()
	if mode == 0 {
		mode = 0o644
	}
	dst, err := root.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, rc); err != nil {
		dst.Close()
		return fmt.Errorf("%s: %w", f.Name, err)
	}
	return dst.Close()
}

// dirCache creates each directory under root at most once. Archives list many
// files per directory, and MkdirAll through an os.Root re-walks every path
// component on each call.
type dirCache struct {
	root *os.Root
	made map[string]bool
}

func newDirCache(root *os.Root) *dirCache {
	return &dirCache{root: root, made: map[string]bool{".": true}}
}

func (c *dirCache) ensure(dir string) error {
	if c.made[dir] {
		return nil
	}
	if err := c.root.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	c.made[dir] = true
	return nil
}

// Archive entries always use forward slashes regardless of platform.
func stripComponents(name string, n int) string {
	if n <= 0 {
		return name
	}
	name = strings.TrimPrefix(name, "./")
	parts := strings.Split(name, "/")
	if len(parts) <= n {
		return ""
	}
	return strings.Join(parts[n:], "/")
}

// hasParentSegment reports whether `name` contains a `..` path segment,
// which would let an archive entry escape its destination directory.
// A substring check would falsely reject legitimate names like "foo..bar".
func hasParentSegment(name string) bool {
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// Archive paths use slash separators on every platform. Reject platform-specific
// separators and volumes before converting to host paths; os.Root also confines
// all filesystem operations, including traversals through earlier symlinks.
func safeArchivePath(name string) bool {
	if name == "" || path.IsAbs(name) || strings.ContainsAny(name, `\:`) || hasParentSegment(name) {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part != "" && part != "." && validateName("archive entry", part) != nil {
			return false
		}
	}
	return true
}

func safeLinkTarget(name, target string) bool {
	if target == "" || path.IsAbs(target) || strings.ContainsAny(target, `\:`) {
		return false
	}
	return safeArchivePath(path.Join(path.Dir(name), target))
}
