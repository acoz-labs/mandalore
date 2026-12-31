package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	githubAPI     = "https://api.github.com"
	releasesPage  = 100
	releasesPages = 10
)

// readPublished lists the repository's published releases, newest version
// first, without a credential. An answer it can't fully read is an error:
// a short list would hide a release.
func readPublished(ctx context.Context, api string) ([]published, error) {
	client := &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var all []published
	for n := 1; n <= releasesPages; n++ {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/repos/acoz-labs/mandalore/releases?per_page=%d&page=%d", api, releasesPage, n), nil)
		if err != nil {
			return nil, err
		}
		r.Header.Set("Accept", "application/vnd.github+json")
		response, err := client.Do(r)
		if err != nil {
			return nil, fmt.Errorf("cannot read GitHub's releases: %w", err)
		}
		raw, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer+1))
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			if response.Header.Get("X-Ratelimit-Remaining") == "0" {
				when := "later"
				if at, err := strconv.ParseInt(response.Header.Get("X-Ratelimit-Reset"), 10, 64); err == nil {
					when = "after " + time.Unix(at, 0).UTC().Format("15:04 UTC")
				}
				return nil, fmt.Errorf("cannot read GitHub's releases: the hourly limit for reads without a login is used up; run this again %s", when)
			}
			return nil, fmt.Errorf("cannot read GitHub's releases: HTTP %d", response.StatusCode)
		}
		if err != nil || len(raw) > maxAnswer {
			return nil, fmt.Errorf("cannot read GitHub's releases: the answer was cut off or too large")
		}
		var list []struct {
			Tag         string     `json:"tag_name"`
			Draft       *bool      `json:"draft"`
			Prerelease  *bool      `json:"prerelease"`
			PublishedAt *time.Time `json:"published_at"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("cannot read GitHub's releases: unexpected answer")
		}
		for _, item := range list {
			if item.Draft == nil || item.Prerelease == nil {
				return nil, fmt.Errorf("cannot read GitHub's releases: unexpected answer")
			}
			if *item.Draft || *item.Prerelease {
				continue
			}
			version, tagged := strings.CutPrefix(item.Tag, "v")
			if _, ok := versionParts(version); !tagged || !ok || item.PublishedAt == nil {
				return nil, fmt.Errorf("GitHub has a published release this page can't show: tag %q", item.Tag)
			}
			at := item.PublishedAt.UTC()
			all = append(all, published{Version: version, Date: at.Format(time.DateOnly), at: at})
		}
		if len(list) < releasesPage {
			if len(all) == 0 {
				return nil, fmt.Errorf("GitHub lists no published release")
			}
			slices.SortFunc(all, func(a, b published) int {
				x, _ := versionParts(a.Version)
				y, _ := versionParts(b.Version)
				return newestFirst(x, y)
			})
			return all, nil
		}
	}
	return nil, fmt.Errorf("cannot read GitHub's releases: more than %d", releasesPage*releasesPages)
}

func latestPublished(all []published) published {
	return slices.MaxFunc(all, func(a, b published) int { return a.at.Compare(b.at) })
}
