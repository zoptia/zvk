package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ============================================================================
// Claude Code reference docs for an installed Zig.
//
// Zig has no stability promise — stdlib and the build system are reorganized
// across releases — and an LLM's training cut-off lags the current compiler.
// So after installing (or switching to) a Zig, zvk lays out the material an
// assistant needs to write code against *this* build instead of from memory:
//
//   <root>/CLAUDE.md (zig section)            always loaded: which command, where the reference is
//   <root>/zig/REFERENCE.<channel>.md         on demand: how to look things up for that build
//   <root>/zig/ADAPTATION.<series>.md         written by the assistant once per series (see prompt)
//   <root>/zig/versions/<ver>/STD_INDEX.md    grep index: one "File.zig: decls" line per std file
//   <root>/zig/versions/<ver>/LANGREF.md      language reference as grep-friendly text
//   <root>/zig/versions/<ver>/release-notes.md  official breaking-change list as text
//   <root>/zig/versions/<ver>/ADAPTATION.prompt.md  the prompt that produces ADAPTATION.<series>.md
//
// Context is the budget. The CLAUDE.md section is a few lines and names only
// the version series ("0.17", "0.18-dev"), so daily nightly updates and patch
// releases leave it byte-identical and Claude Code's prompt cache keeps hitting.
// Everything else is read on demand; the large sources (langref ~440 KB, notes
// ~90 KB) are converted from HTML to Markdown so the assistant can grep their
// "#" outline and read one section instead of a whole file. The distilled
// ADAPTATION notes are kept per series, not per build, so they survive nightly
// pruning and are written once instead of every day.
//
// zvk never calls an LLM. Files are rewritten only when their content changes.
// Everything here is best-effort: a failure prints an advisory and never fails
// the install.
//
// Disable with ZVK_NO_DOCS (skip all of it) or ZVK_NO_CLAUDE_MD (keep the
// reference docs but don't write into ~/.claude).
// ============================================================================

// zigDocNote prints a non-fatal advisory; doc generation must not break install.
func zigDocNote(stdout io.Writer, format string, args ...any) {
	fmt.Fprintf(stdout, "[zvk zig] note: "+format+"\n", args...)
}

// zigSeries is the part of a version that changes the language and std: the
// minor series for a release ("0.17.1" → "0.17") or "<minor>-dev" for a
// nightly ("0.18.0-dev.1295+1fb0e6330" → "0.18-dev").
func zigSeries(version string) string {
	base, dev := version, false
	if i := strings.IndexByte(version, '-'); i >= 0 {
		base, dev = version[:i], true
	}
	parts := strings.Split(base, ".")
	if len(parts) >= 2 {
		base = parts[0] + "." + parts[1]
	}
	if dev {
		return base + "-dev"
	}
	return base
}

func writeZigDocs(root, version, channel string, stdout io.Writer) {
	if os.Getenv("ZVK_NO_DOCS") != "" {
		return
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		absRoot = root
	}
	d := zigDocPaths(absRoot, version, channel)

	// release-notes.md — the official breaking-change list, as text. Only tagged
	// releases publish notes (a nightly's would-be URL 404s), so nightly points
	// at the master std commit log instead. An existing snapshot is reused, so
	// `zig use` works offline.
	notesURL := ""
	if channel != "nightly" {
		if url, ok := readNotesSource(d.notes); ok {
			notesURL = url
		} else if data, url, err := fetchZigReleaseNotes(version, downloadToMemory); err != nil {
			zigDocNote(stdout, "could not fetch release notes (%v); REFERENCE keeps the online URL", err)
		} else {
			md := "<!-- Source: " + url + " -->\n\n" + htmlToMarkdown(bytes.NewReader(data))
			if err := writeFileAtomic(d.notes, []byte(md), 0o644); err != nil {
				zigDocNote(stdout, "could not save release notes: %v", err)
			} else {
				notesURL = url
			}
		}
		os.Remove(filepath.Join(d.versionDir, "release-notes.html")) // older zvk kept raw HTML
	}

	// LANGREF.md — the bundled language reference, as text.
	if !fileExists(d.langref) {
		if f, err := os.Open(filepath.Join(d.versionDir, "doc", "langref.html")); err == nil {
			md := htmlToMarkdown(f)
			f.Close()
			if err := writeFileAtomic(d.langref, []byte(md), 0o644); err != nil {
				zigDocNote(stdout, "could not write LANGREF.md: %v", err)
			}
		}
	}

	if idx, err := buildStdIndex(version, d.std); err != nil {
		zigDocNote(stdout, "could not index stdlib: %v", err)
	} else if _, err := writeFileIfChanged(d.index, []byte(idx), 0o644); err != nil {
		zigDocNote(stdout, "could not write STD_INDEX.md: %v", err)
	}
	if _, err := writeFileIfChanged(d.prompt, []byte(adaptationPrompt(version, d, notesURL != "")), 0o644); err != nil {
		zigDocNote(stdout, "could not write ADAPTATION.prompt.md: %v", err)
	}
	if _, err := writeFileIfChanged(d.reference, []byte(zigReference(channel, version, d, notesURL)), 0o644); err != nil {
		zigDocNote(stdout, "could not write %s: %v", filepath.Base(d.reference), err)
	}

	// CLAUDE.md — the always-loaded section (zigClaudeSection) reads the
	// active channels. ZVK_NO_CLAUDE_MD is honoured inside refreshZvkClaudeMd.
	refreshZvkClaudeMd(absRoot, stdout)

	fmt.Fprintf(stdout, "[zvk zig] Claude Code reference: %s\n", d.reference)
}

// zigDocs are the paths of one build's reference material.
type zigDocs struct {
	versionDir, std, index, langref, notes, prompt, reference, adaptation string
}

func zigDocPaths(absRoot, version, channel string) zigDocs {
	vd := zigDirs.versionDir(absRoot, version)
	zigRoot := filepath.Join(absRoot, "zig")
	return zigDocs{
		versionDir: vd,
		std:        filepath.Join(vd, "lib", "std"),
		index:      filepath.Join(vd, "STD_INDEX.md"),
		langref:    filepath.Join(vd, "LANGREF.md"),
		notes:      filepath.Join(vd, "release-notes.md"),
		prompt:     filepath.Join(vd, "ADAPTATION.prompt.md"),
		reference:  filepath.Join(zigRoot, "REFERENCE."+channel+".md"),
		adaptation: filepath.Join(zigRoot, "ADAPTATION."+zigSeries(version)+".md"),
	}
}

// readNotesSource returns the source URL recorded on the first line of a saved
// release-notes.md.
func readNotesSource(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	first, _, _ := strings.Cut(string(data), "\n")
	url, ok := strings.CutPrefix(first, "<!-- Source: ")
	url, ok2 := strings.CutSuffix(url, " -->")
	return url, ok && ok2 && url != ""
}

// zigReleaseNotesURL maps a version to its official release-notes URL. Release
// uses its own version; nightly ("0.17.0-dev.356+...") points at the in-progress
// notes for that minor (everything before the first "-").
func zigReleaseNotesURL(version string) string {
	notesVer := version
	if i := strings.IndexByte(version, '-'); i >= 0 {
		notesVer = version[:i]
	}
	return "https://ziglang.org/download/" + notesVer + "/release-notes.html"
}

// zigReleaseNotesURLs lists where a tagged release's notes may live, most
// specific first. Zig publishes one release-notes page per minor series, not per
// patch release, and not always at x.y.0 (0.17.1 → 0.17.0, but 0.15.2 → 0.15.1
// because 0.15.0 has none), so the candidates walk the patch number down to 0.
func zigReleaseNotesURLs(version string) []string {
	urls := []string{zigReleaseNotesURL(version)}
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return urls
	}
	patch, err := strconv.Atoi(parts[2])
	if err != nil {
		return urls
	}
	for p := patch - 1; p >= 0; p-- {
		urls = append(urls, zigReleaseNotesURL(fmt.Sprintf("%s.%s.%d", parts[0], parts[1], p)))
	}
	return urls
}

// fetchZigReleaseNotes downloads the first candidate page that exists and
// returns it with its URL. On failure it reports the error for the exact
// version's URL.
func fetchZigReleaseNotes(version string, get func(url string) ([]byte, error)) ([]byte, string, error) {
	var firstErr error
	for _, url := range zigReleaseNotesURLs(version) {
		data, err := get(url)
		if err == nil {
			return data, url, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, "", firstErr
}

// ----------------------------------------------------------------------------
// stdlib symbol index
// ----------------------------------------------------------------------------

// buildStdIndex lists, for each top-level lib/std file, its column-0 `pub`
// declarations — not the ~25k-decl full tree. Each line carries its file name,
// so a grep hit says where a symbol lives without reading anything else.
func buildStdIndex(version, stdRoot string) (string, error) {
	entries, err := os.ReadDir(stdRoot)
	if err != nil {
		return "", err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var b strings.Builder
	fmt.Fprintf(&b, "# Zig %s stdlib index: `File.zig: column-0 pub decls`, relative to `%s`. Grep it; don't read it whole.\n\n", version, stdRoot)
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name()+"/")
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".zig") {
			continue
		}
		syms, err := topLevelPubSymbols(filepath.Join(stdRoot, name))
		if err != nil || len(syms) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%s: %s\n", name, strings.Join(syms, ", "))
	}
	if len(dirs) > 0 {
		fmt.Fprintf(&b, "\nSubdirectories: %s\n", strings.Join(dirs, " "))
	}
	return b.String(), nil
}

func topLevelPubSymbols(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		var rest string
		switch {
		case strings.HasPrefix(line, "pub fn "):
			rest = line[len("pub fn "):]
		case strings.HasPrefix(line, "pub const "):
			rest = line[len("pub const "):]
		default:
			continue
		}
		if name := leadingIdent(rest); name != "" {
			out = append(out, name)
		}
	}
	return out, nil
}

// leadingIdent reads the identifier at the start of s (up to the first char that
// can't be part of an identifier).
func leadingIdent(s string) string {
	end := 0
	for end < len(s) {
		c := s[end]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			end++
			continue
		}
		break
	}
	return s[:end]
}

// ----------------------------------------------------------------------------
// REFERENCE.<channel>.md and the adaptation prompt
// ----------------------------------------------------------------------------

// zigReference is what the assistant reads before writing Zig: a short,
// search-first guide. Paths are given once; sizes say why not to read the big
// files whole. notesURL is "" when no local release notes exist.
func zigReference(channel, version string, d zigDocs, notesURL string) string {
	kb := func(path string) string {
		if info, err := os.Stat(path); err == nil {
			return fmt.Sprintf("%d KB", (info.Size()+512)/1024)
		}
		return "missing"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# `%s` — Zig %s (%s)\n\n", zigCmdForChannel(channel), version, channel)
	b.WriteString("<!-- Generated by zvk; do not edit. -->\n\n")
	b.WriteString("Your training data predates this Zig and its std API changed since. Verify against the local sources below, not memory.\n\n")
	fmt.Fprintf(&b, "1. **Read `%s` first if it exists**: distilled notes on what changed in %s. ", d.adaptation, zigSeries(version))
	fmt.Fprintf(&b, "If it does not, offer to create it by following `%s`; it is written once per series and saves later sessions from re-reading the sources.\n", d.prompt)
	b.WriteString("2. **Search, don't read whole files** (`grep -n`; for the Markdown files, `grep -n '^#'` gives the outline, then read one section):\n")
	fmt.Fprintf(&b, "   - std source: `%s` — `grep -rn 'pub fn name' <dir>` gives the exact signature\n", d.std)
	fmt.Fprintf(&b, "   - std index (%s), one `File.zig: decls` line per file: `%s`\n", kb(d.index), d.index)
	fmt.Fprintf(&b, "   - language reference (%s): `%s`\n", kb(d.langref), d.langref)
	if notesURL != "" {
		fmt.Fprintf(&b, "   - release notes for %s (%s): `%s`\n", zigSeries(version), kb(d.notes), d.notes)
	}
	b.WriteString("3. **std entry points** (under the std source dir): I/O `Io.zig` `Io/` · files `fs.zig` `fs/` · HTTP `http.zig` `http/` · process/env `process.zig` · build `Build.zig` `Build/` · `crypto/` · `compress/` `tar.zig` · `json/` · `fmt.zig` · containers `array_list.zig` `hash_map.zig` · allocators `heap/` `mem/Allocator.zig` · `Thread/`\n")
	if channel == "nightly" {
		b.WriteString("\nNightly std changes between builds without notes; the local source is the only reliable reference. ")
		b.WriteString("For \"it broke after an update\", see https://github.com/ziglang/zig/commits/master/lib/std\n")
	}
	b.WriteString("\nOnline: ")
	docVer := version
	if channel == "nightly" {
		docVer = "master"
	}
	fmt.Fprintf(&b, "https://ziglang.org/documentation/%s/ (std: …/std/)", docVer)
	if notesURL != "" {
		fmt.Fprintf(&b, " · %s", notesURL)
	}
	b.WriteString("\n")
	return b.String()
}

func adaptationPrompt(version string, d zigDocs, notesLocal bool) string {
	series := zigSeries(version)
	var b strings.Builder
	fmt.Fprintf(&b, "# Adaptation prompt — Zig %s\n\n", series)
	b.WriteString("<!-- Generated by zvk; do not edit. -->\n\n")
	fmt.Fprintf(&b, "Write `%s`: a short cheat sheet of what changed in Zig %s that a model trained on older Zig would get wrong. ", d.adaptation, series)
	b.WriteString("Later sessions read it instead of the sources, so keep it under ~4 KB and make every line count.\n\n")
	b.WriteString("Sources (search them; don't read whole files):\n\n")
	if notesLocal {
		fmt.Fprintf(&b, "- `%s` — official release notes. `grep -n '^#'` for the outline; read the language, std and build-system sections.\n", d.notes)
	} else {
		b.WriteString("- https://github.com/ziglang/zig/commits/master/lib/std — recent std changes (a dev build has no release notes)\n")
	}
	fmt.Fprintf(&b, "- `%s` — `File.zig: decls` per std file\n", d.index)
	fmt.Fprintf(&b, "- `%s` — std source; confirm every signature here\n\n", d.std)
	b.WriteString("Contents:\n\n")
	b.WriteString("1. **Outdated in memory**: old form → new form, for renamed, moved or removed APIs and syntax.\n")
	b.WriteString("2. **High-risk areas** (I/O, allocators, build system): the current canonical usage.\n")
	b.WriteString("3. **Idioms that compile on this build**: allocator setup, ArrayList, reading a file, a minimal build.zig.\n\n")
	b.WriteString("Cite the local file:line for each claim. Mark anything you could not verify locally as UNVERIFIED.\n")
	return b.String()
}

// ----------------------------------------------------------------------------
// The always-loaded CLAUDE.md section
// ----------------------------------------------------------------------------

func zigCmdForChannel(channel string) string {
	if channel == "nightly" {
		return "zig-nightly"
	}
	return "zig"
}

// zigClaudeSection is the zig part of <root>/CLAUDE.md, loaded into every
// Claude Code session. It names version series only, so it stays byte-identical
// across nightly updates and patch releases (stable prompt-cache prefix), and
// says just enough to pick a command and find the reference. It is "" when no
// zig channel is active.
func zigClaudeSection(absRoot string) string {
	zigRoot := filepath.Join(absRoot, "zig")
	relVer, _ := zigDirs.readActive(absRoot, "release")
	nightlyVer, _ := zigDirs.readActive(absRoot, "nightly")
	ref := func(channel string) string {
		return "`" + filepath.Join(zigRoot, "REFERENCE."+channel+".md") + "`"
	}
	var b strings.Builder
	b.WriteString("# Zig (managed by zvk)\n\n")
	switch {
	case relVer != "" && nightlyVer != "":
		fmt.Fprintf(&b, "- `zig` is Zig %s; `zig-nightly` is Zig %s. Use `zig-nightly` only when a project's `build.zig.zon` `minimum_zig_version` is a dev version newer than %s.\n",
			zigSeries(relVer), zigSeries(nightlyVer), zigSeries(relVer))
		fmt.Fprintf(&b, "- Before writing Zig, read the reference for the command you use: %s, %s.\n", ref("release"), ref("nightly"))
	case relVer != "":
		fmt.Fprintf(&b, "- `zig` is Zig %s. Before writing Zig, read %s.\n", zigSeries(relVer), ref("release"))
	case nightlyVer != "":
		fmt.Fprintf(&b, "- `zig-nightly` is Zig %s (`zig` is not installed). Before writing Zig, read %s.\n", zigSeries(nightlyVer), ref("nightly"))
	default:
		return ""
	}
	return b.String()
}
