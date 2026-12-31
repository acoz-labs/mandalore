package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	repository     = "https://github.com/acoz-labs/mandalore"
	releaseHeading = "## On the product page"
)

// release is one published version as the page shows it.
type release struct {
	Version string
	Date    string // The UTC publication day, YYYY-MM-DD; empty until published.
	Entries []string
	parts   [3]int
}

func (r release) URL() string { return repository + "/releases/tag/v" + r.Version }

func (r release) LongDate() string {
	day, err := time.Parse(time.DateOnly, r.Date)
	if err != nil {
		return r.Date
	}
	return day.Format("January 2, 2006")
}

var (
	releaseFile = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+\.md$`)
	stable      = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)
)

func versionParts(version string) (parts [3]int, ok bool) {
	m := stable.FindStringSubmatch(version)
	if m == nil {
		return parts, false
	}
	for i := range parts {
		parts[i], _ = strconv.Atoi(m[i+1])
	}
	return parts, true
}

func newestFirst(a, b [3]int) int { return slices.Compare(b[:], a[:]) }

// readReleases reads docs/releases/X.Y.Z.md. A file's name gives its version;
// its last section holds the date and the changelog entries. It returns the
// dated releases, newest first, and the versions with no date, which the page
// never shows. No other file in the folder is opened.
func readReleases(dir string) (dated []release, undated []string, err error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range files {
		if !releaseFile.MatchString(f.Name()) {
			continue
		}
		version := strings.TrimSuffix(f.Name(), ".md")
		parts, ok := versionParts(version)
		if !ok {
			return nil, nil, fmt.Errorf("%s: %q isn't a stable version", f.Name(), version)
		}
		text, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			return nil, nil, err
		}
		r, err := parseSection(string(text))
		if err != nil {
			return nil, nil, fmt.Errorf("docs/releases/%s: %w", f.Name(), err)
		}
		r.Version, r.parts = version, parts
		if r.Date == "" {
			undated = append(undated, version)
			continue
		}
		dated = append(dated, r)
	}
	if len(dated) == 0 {
		return nil, nil, errors.New("no release has a publication date")
	}
	slices.SortFunc(dated, func(a, b release) int { return newestFirst(a.parts, b.parts) })
	return dated, undated, nil
}

// parseSection reads the page's section: an optional "Published: DATE" line,
// then one "- " line an entry. Anything else is refused, not skipped.
func parseSection(text string) (r release, err error) {
	lines := strings.Split(text, "\n")
	at := slices.Index(lines, releaseHeading)
	if at < 0 {
		return r, nil
	}
	if slices.Contains(lines[at+1:], releaseHeading) {
		return r, fmt.Errorf("%q appears twice", releaseHeading)
	}
	for _, line := range lines[at+1:] {
		date, isDate := strings.CutPrefix(line, "Published: ")
		entry, isEntry := strings.CutPrefix(line, "- ")
		switch {
		case line == "":
		case isDate && r.Date == "" && len(r.Entries) == 0:
			if day, err := time.Parse(time.DateOnly, date); err != nil || day.Format(time.DateOnly) != date {
				return r, fmt.Errorf("the publication date must be a real day written YYYY-MM-DD, not %q", date)
			}
			r.Date = date
		case isEntry && strings.TrimSpace(entry) == entry && entry != "":
			r.Entries = append(r.Entries, entry)
		default:
			return r, fmt.Errorf("%q isn't a publication date or a one-line changelog entry under %q", line, releaseHeading)
		}
	}
	if len(r.Entries) == 0 {
		return r, fmt.Errorf("%q has no changelog entry", releaseHeading)
	}
	return r, nil
}

// published is a release GitHub has published: not a draft or a prerelease.
type published struct {
	Version string
	Date    string
	at      time.Time
}

// compareReleases says how the page's releases differ from GitHub's, one
// message a release. None means the page shows every published release, and
// so that its first one is the highest published version.
func compareReleases(dated []release, undated []string, onGitHub []published) []string {
	var problems []string
	known := map[string]published{}
	for _, p := range onGitHub {
		known[p.Version] = p
	}
	shown := map[string]bool{}
	for _, r := range dated {
		shown[r.Version] = true
		p, ok := known[r.Version]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s has a publication date here, but GitHub has no published release of it", r.Version))
		} else if p.Date != r.Date {
			problems = append(problems, fmt.Sprintf("%s was published on %s (UTC), but docs/releases/%s.md says %s", r.Version, p.Date, r.Version, r.Date))
		}
	}
	missing := slices.DeleteFunc(slices.Clone(onGitHub), func(p published) bool { return shown[p.Version] })
	slices.SortFunc(missing, func(a, b published) int { return cmp.Compare(a.Version, b.Version) })
	for _, p := range missing {
		if slices.Contains(undated, p.Version) {
			problems = append(problems, fmt.Sprintf("%s is published but undated here: add the line \"Published: %s\" under %q in docs/releases/%s.md", p.Version, p.Date, releaseHeading, p.Version))
			continue
		}
		where := "at its tag, v" + p.Version
		if strings.HasPrefix(p.Version, "2.") {
			where += ", which is on the 2.x branch"
		}
		problems = append(problems, fmt.Sprintf("%s is published but has no notes here: create docs/releases/%s.md from its notes (%s), ending with a section %q that holds \"Published: %s\" and its changelog entries", p.Version, p.Version, where, releaseHeading, p.Date))
	}
	return problems
}
