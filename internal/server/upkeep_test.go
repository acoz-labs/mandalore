package server

import (
	"context"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"
	_ "time/tzdata" // the zones below don't depend on the machine's zoneinfo

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// pruneZones are server time zones the prune cutoffs must not depend on.
// Los Angeles and Berlin leave daylight saving time inside the 90 days
// before December 2026 (on November 1 and October 25), Sydney enters it
// (on October 4), and Tokyo has none.
var pruneZones = []string{"UTC", "America/Los_Angeles", "Europe/Berlin", "Australia/Sydney", "Asia/Tokyo"}

// unstartedServer is a server whose loops aren't running, so its upkeep
// tasks run only when a test runs them, against the test's clock.
func unstartedServer(t *testing.T, slug string) *Server {
	t.Helper()
	s, err := newServer(testConfig(t, testfixture.NewServerSignet(t, slug)), io.Discard, fastTiming)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// runTask runs the upkeep task with this name and scope and requires it to
// succeed.
func runTask(t *testing.T, s *Server, name, scope string) {
	t.Helper()
	for _, task := range s.tasks() {
		if task.Name == name && task.Scope == scope {
			if r := task.Run(context.Background()); r.State != serverdb.HealthOK {
				t.Fatalf("%s: %+v", name, r)
			}
			return
		}
	}
	t.Fatalf("no %s task for %s", name, scope)
}

// The daily observations task keeps the last 90 UTC days, whatever the
// server's time zone: just before and just after midnight UTC, and in the
// zone's evening (#355).
func TestObservationsArePrunedAfter90Days(t *testing.T) {
	s := unstartedServer(t, "prune")
	for _, zone := range pruneZones {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		for _, at := range []time.Time{
			time.Date(2026, 12, 2, 23, 59, 59, 0, time.UTC),
			time.Date(2026, 12, 3, 0, 0, 1, 0, time.UTC),
			time.Date(2026, 12, 2, 20, 0, 0, 0, loc),
			time.Date(2026, 12, 2, 23, 30, 0, 0, loc),
		} {
			now := at.In(loc)
			s.clock = func() time.Time { return now }
			// The first kept day, counted on the UTC calendar.
			y, m, d := now.UTC().Date()
			first := time.Date(y, m, d-observationDays, 0, 0, 0, 0, time.UTC)
			if _, err := s.state.DB.Writer.Exec("DELETE FROM client_observations"); err != nil {
				t.Fatal(err)
			}
			for _, day := range []time.Time{first.AddDate(0, 0, -1), first, first.AddDate(0, 0, 1)} {
				if _, err := s.state.DB.Writer.Exec("INSERT INTO client_observations VALUES ('c1', 'a', ?, 'search', '', 1, 0)", day.Format(time.DateOnly)); err != nil {
					t.Fatal(err)
				}
			}
			runTask(t, s, "observations", serverdb.HealthScopeServer)
			var kept []string
			rows, err := s.state.DB.Reader.Query("SELECT day FROM client_observations ORDER BY day")
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var day string
				if err := rows.Scan(&day); err != nil {
					t.Fatal(err)
				}
				kept = append(kept, day)
			}
			rows.Close()
			if want := []string{first.Format(time.DateOnly), first.AddDate(0, 0, 1).Format(time.DateOnly)}; !slices.Equal(kept, want) {
				t.Errorf("%s at %s: kept %v, want %v", zone, now.Format(time.RFC3339), kept, want)
			}
		}
	}
}

// The daily request-key task prunes keys recorded more than 30 days of 24
// hours ago, whatever the server's time zone, across a daylight-saving
// change (#355).
func TestRequestKeysArePrunedAfter30DaysInAnyZone(t *testing.T) {
	s := unstartedServer(t, "keys")
	g := s.signets["/mcp"]
	store, err := g.memory.Store()
	if err != nil {
		t.Fatal(err)
	}
	db := store.DB()
	for _, zone := range pruneZones {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		for _, at := range []time.Time{
			time.Date(2026, 11, 15, 23, 59, 59, 0, time.UTC),
			time.Date(2026, 11, 16, 0, 0, 1, 0, time.UTC),
			time.Date(2026, 11, 15, 20, 0, 0, 0, loc),
		} {
			now := at.In(loc)
			s.clock = func() time.Time { return now }
			cutoff := now.Add(-30 * 24 * time.Hour)
			if _, err := db.Writer().Exec("DELETE FROM requests"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Writer().Exec(fmt.Sprintf("INSERT INTO requests (request_key, tool, digest, result, at) VALUES ('old', 't', 'd', '{}', %d), ('recent', 't', 'd', '{}', %d)",
				cutoff.Add(-time.Minute).UnixNano(), cutoff.Add(time.Minute).UnixNano())); err != nil {
				t.Fatal(err)
			}
			runTask(t, s, "request keys", g.config.Slug)
			var kept []string
			rows, err := db.Reader().Query("SELECT request_key FROM requests ORDER BY request_key")
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var k string
				if err := rows.Scan(&k); err != nil {
					t.Fatal(err)
				}
				kept = append(kept, k)
			}
			rows.Close()
			if !slices.Equal(kept, []string{"recent"}) {
				t.Errorf("%s at %s: kept %v, want [recent]", zone, now.Format(time.RFC3339), kept)
			}
		}
	}
}
