// Command changelog folds changelog fragments into CHANGELOG.md.
//
// Every PR used to add its entry to the end of the same heading in
// CHANGELOG.md's [Unreleased], so every merge put the next PR in conflict, and
// its CI did not start until someone rebased it by hand. A PR now writes its
// entry to a file of its own, changes/<heading>/<name>.md, which no other PR
// touches. At release, `make changelog` runs this to move each fragment to the
// end of its heading in [Unreleased] and delete the file. What [Unreleased]
// already says is left as it is. See changes/README.md and #406.
//
// Any fragment that cannot be folded in stops the run before anything is
// written, so a release never has half of its fragments in the changelog and
// the rest deleted.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// headings in Keep a Changelog order; a heading [Unreleased] lacks is made
// in this order. The directory under changes/ is the lower-case name.
var headings = []string{"Added", "Changed", "Deprecated", "Removed", "Fixed", "Security"}

type fragment struct {
	section string // directory name: added, changed, ...
	name    string // file name, which orders fragments of one heading
	body    string
}

func headingOf(section string) (int, bool) {
	for i, h := range headings {
		if strings.ToLower(h) == section {
			return i, true
		}
	}
	return 0, false
}

// entryLines checks that a fragment is one or more list entries and returns
// its lines without leading or trailing blank lines.
func entryLines(f fragment) ([]string, error) {
	body := strings.TrimRight(f.body, " \t\r\n")
	body = strings.TrimLeft(body, "\r\n")
	if body == "" {
		return nil, fmt.Errorf("%s/%s is empty", f.section, f.name)
	}
	if !strings.HasPrefix(body, "- ") {
		return nil, fmt.Errorf("%s/%s must start with a list entry (\"- \"), as CHANGELOG.md's entries do", f.section, f.name)
	}
	lines := strings.Split(body, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t\r")
		if strings.HasPrefix(l, "#") {
			return nil, fmt.Errorf("%s/%s has a heading; its directory is its heading", f.section, f.name)
		}
	}
	return lines, nil
}

// apply returns changelog with frags folded into its [Unreleased] section.
func apply(changelog string, frags []fragment) (string, error) {
	if len(frags) == 0 {
		return changelog, nil
	}
	bySection := map[int][]fragment{}
	for _, f := range frags {
		i, ok := headingOf(f.section)
		if !ok {
			return "", fmt.Errorf("%s/%s: unknown heading %q (one of %s)", f.section, f.name, f.section, strings.ToLower(strings.Join(headings, ", ")))
		}
		bySection[i] = append(bySection[i], f)
	}

	trailingNewline := strings.HasSuffix(changelog, "\n")
	lines := strings.Split(strings.TrimSuffix(changelog, "\n"), "\n")
	start := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "## [Unreleased]") {
			start = i
			break
		}
	}
	if start < 0 {
		return "", errors.New("CHANGELOG.md has no \"## [Unreleased]\" section")
	}

	for hi, h := range headings {
		fs := bySection[hi]
		if len(fs) == 0 {
			continue
		}
		sort.Slice(fs, func(a, b int) bool { return fs[a].name < fs[b].name })
		var entries []string
		for _, f := range fs {
			el, err := entryLines(f)
			if err != nil {
				return "", err
			}
			entries = append(entries, el...)
		}

		// Recomputed for each heading, since the previous one moved lines.
		end := len(lines)
		for i := start + 1; i < len(lines); i++ {
			if strings.HasPrefix(lines[i], "## ") {
				end = i
				break
			}
		}
		at, later := -1, -1
		for i := start + 1; i < end; i++ {
			if !strings.HasPrefix(lines[i], "### ") {
				continue
			}
			name := strings.TrimSpace(lines[i][4:])
			if name == h && at < 0 {
				at = i // the first, if a heading appears twice
			}
			if j, ok := headingOf(strings.ToLower(name)); ok && j > hi && later < 0 {
				later = i
			}
		}

		var ins []string
		var pos int
		switch {
		case at >= 0:
			// After the heading's last line of text.
			sectionEnd := end
			for i := at + 1; i < end; i++ {
				if strings.HasPrefix(lines[i], "### ") {
					sectionEnd = i
					break
				}
			}
			pos = lastText(lines, at, sectionEnd) + 1
			ins = entries
			if pos == at+1 {
				ins = append([]string{""}, entries...)
			}
		case later >= 0:
			pos = later
			ins = append(append([]string{"### " + h, ""}, entries...), "")
		default:
			pos = lastText(lines, start, end) + 1
			ins = append([]string{"", "### " + h, ""}, entries...)
		}
		lines = append(lines[:pos], append(ins, lines[pos:]...)...)
	}

	out := strings.Join(lines, "\n")
	if trailingNewline {
		out += "\n"
	}
	return out, nil
}

// lastText is the index of the last non-blank line in lines[from:to], or from.
func lastText(lines []string, from, to int) int {
	for i := to - 1; i > from; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			return i
		}
	}
	return from
}

// collect reads every fragment under dir. A file it does not understand is an
// error rather than skipped, since a skipped entry is one the release silently
// leaves out. dir's README.md and any .gitkeep are not fragments.
func collect(dir string) ([]fragment, []string, error) {
	var frags []fragment
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == "." {
			return nil
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if d.IsDir() {
			if len(parts) > 1 {
				return fmt.Errorf("%s: a fragment is a file directly under its heading's directory", rel)
			}
			if _, ok := headingOf(parts[0]); !ok {
				return fmt.Errorf("%s: unknown heading %q (one of %s)", rel, parts[0], strings.ToLower(strings.Join(headings, ", ")))
			}
			return nil
		}
		if d.Name() == ".gitkeep" || (len(parts) == 1 && d.Name() == "README.md") {
			return nil
		}
		if len(parts) == 1 {
			return fmt.Errorf("%s: a fragment goes in its heading's directory, such as changes/fixed/%s", rel, d.Name())
		}
		if filepath.Ext(d.Name()) != ".md" {
			return fmt.Errorf("%s: a fragment is a .md file", rel)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		frags = append(frags, fragment{section: parts[0], name: d.Name(), body: string(b)})
		paths = append(paths, p)
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	return frags, paths, err
}

// run folds the fragments under dir into the changelog at path and deletes
// them, or with check only reports whether it could. It returns how many
// fragments there were.
func run(path, dir string, check bool) (int, error) {
	frags, paths, err := collect(dir)
	if err != nil {
		return 0, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	out, err := apply(string(b), frags)
	if err != nil {
		return 0, err
	}
	if check || len(frags) == 0 {
		return len(frags), nil
	}

	// Written whole before any fragment is deleted: a failed write leaves
	// both the old changelog and every fragment in place.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".changelog-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(out); err != nil {
		tmp.Close()
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if info, err := os.Stat(path); err == nil {
		_ = os.Chmod(tmp.Name(), info.Mode().Perm())
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return 0, err
	}
	for _, p := range paths {
		if err := os.Remove(p); err != nil {
			return 0, fmt.Errorf("the changelog is written, but %s is not deleted: %w", p, err)
		}
	}
	return len(frags), nil
}

func main() {
	path := flag.String("changelog", "CHANGELOG.md", "the changelog to fold the fragments into")
	dir := flag.String("dir", "changes", "the directory of fragments")
	check := flag.Bool("check", false, "only report whether the fragments fold in; write and delete nothing")
	release := flag.String("release", "", "check that the changelog's section for this version keeps docs/stability.md, and change nothing")
	flag.Parse()

	if *release != "" {
		b, err := os.ReadFile(*path)
		if err == nil {
			err = checkRelease(string(b), *release)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "changelog:", err)
			os.Exit(1)
		}
		fmt.Printf("v%s keeps docs/stability.md\n", strings.TrimPrefix(*release, "v"))
		return
	}

	n, err := run(*path, *dir, *check)
	if err != nil {
		fmt.Fprintln(os.Stderr, "changelog:", err)
		os.Exit(1)
	}
	switch {
	case *check:
		fmt.Printf("%d fragment(s) fold into %s\n", n, *path)
	case n == 0:
		fmt.Println("no fragments under", *dir)
	default:
		fmt.Printf("folded %d fragment(s) into %s and deleted them\n", n, *path)
	}
}
