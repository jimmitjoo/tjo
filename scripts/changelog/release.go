package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	semver = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

	// A breaking entry says so in bold, in one of the ways the changelog has
	// written it: "**Breaking: ...**" or "**Auth (breaking): ...**" as its
	// lead, or "**Breaking change:**" further on. The word in plain text, as
	// in "no longer breaks", is not a marker.
	breakingLead   = regexp.MustCompile(`(?i)^- \*\*[^*]*\(breaking\)`)
	breakingMarker = regexp.MustCompile(`(?i)\*\*breaking\b`)

	deprecatedIn = regexp.MustCompile(`(?i)deprecated in v(\d+)\.(\d+)`)
)

// checkRelease reports whether the section of changelog that version ships
// keeps docs/stability.md's promise (#179):
//
//   - Only a release that may break an application has an entry marked
//     breaking or anything under Removed. Before v1.0 that is a minor release;
//     from v1.0 it is a major release. A patch release never breaks.
//   - Every entry under Removed names the release that deprecated what it
//     removes ("deprecated in v0.24.0"), and that is an earlier minor line, so
//     an application had at least one release with the warning.
//   - The one exception is a security fix that cannot be made without
//     breaking: it may ship in any minor release, under Security.
func checkRelease(changelog, version string) error {
	m := semver.FindStringSubmatch(version)
	if m == nil {
		return fmt.Errorf("%q is not a major.minor.patch version", version)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	patch, _ := strconv.Atoi(m[3])
	v := m[1] + "." + m[2] + "." + m[3]
	mayBreak := patch == 0 && (major == 0 || minor == 0)

	section, ok := releaseSection(changelog, v)
	if !ok {
		return fmt.Errorf("CHANGELOG.md has no '## [%s]' section", v)
	}

	var problems []string
	for _, entry := range entries(section) {
		first := entry.text
		if i := strings.IndexByte(first, '\n'); i >= 0 {
			first = first[:i]
		}
		removed := strings.HasPrefix(entry.heading, "### Removed")
		breaks := removed || breakingLead.MatchString(first) || breakingMarker.MatchString(entry.text)
		securityFix := strings.HasPrefix(entry.heading, "### Security") && patch == 0
		if breaks && !mayBreak && !securityFix {
			problems = append(problems, fmt.Sprintf("v%s may not break an application (docs/stability.md), but it ships: %s", v, first))
			continue
		}
		if removed {
			d := deprecatedIn.FindStringSubmatch(entry.text)
			if d == nil {
				problems = append(problems, fmt.Sprintf("a removal does not say which release deprecated it (\"deprecated in vX.Y\"): %s", first))
				continue
			}
			dMajor, _ := strconv.Atoi(d[1])
			dMinor, _ := strconv.Atoi(d[2])
			if dMajor > major || (dMajor == major && dMinor >= minor) {
				problems = append(problems, fmt.Sprintf("a removal in v%s was deprecated in v%s.%s, not in an earlier minor line: %s", v, d[1], d[2], first))
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "\n"))
	}
	return nil
}

// releaseSection is the text under "## [v]", up to the next release.
func releaseSection(changelog, v string) (string, bool) {
	start := strings.Index(changelog, "\n## ["+v+"]")
	if start < 0 {
		return "", false
	}
	rest := changelog[start+1:]
	if end := strings.Index(rest[1:], "\n## ["); end >= 0 {
		rest = rest[:end+1]
	}
	return rest, true
}

type entry struct {
	heading string // the ### heading it is under
	text    string // the "- " line and its continuation lines
}

// entries are the top-level list entries of a section, each with the ###
// heading it is under. An entry is its "- " line and the indented lines
// after it.
func entries(section string) []entry {
	var out []entry
	heading := ""
	for _, line := range strings.Split(section, "\n") {
		switch {
		case strings.HasPrefix(line, "#"):
			heading = strings.TrimSpace(line)
		case strings.HasPrefix(line, "- "):
			out = append(out, entry{heading: heading, text: line})
		case len(out) > 0 && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")):
			// An entry's wrapped lines and paragraphs are indented.
			out[len(out)-1].text += "\n" + line
		}
	}
	return out
}
