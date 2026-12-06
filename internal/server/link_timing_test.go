package server

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/testfixture"
)

// TestLinkBackfillTimes prints, for the PR (#407), how long the link
// queue takes to build the jobs for 448 unlinked records of a 5,000-record
// signet, and signet_status's p50 and p95 there. Every record carries the
// word "garden", so each candidate query matches all 5,000 records: the
// worst case, with 2 KiB bodies, all of which the query reads. It runs only when MANDALORE_LINK_TIMING=1, on a plain build.
func TestLinkBackfillTimes(t *testing.T) {
	if os.Getenv("MANDALORE_LINK_TIMING") != "1" {
		t.Skip("set MANDALORE_LINK_TIMING=1 to measure")
	}
	if raceEnabled {
		t.Skip("timed: a plain build only")
	}
	const records, unlinked = 5000, 448
	sig := testfixture.NewServerSignet(t, "linktiming")
	nameBounties(t, sig, "garden")
	m, err := memory.OpenServiceDB(sig.Database, memory.Authorship{DeviceID: sig.DeviceID, Actor: "Example", Harness: "test"}, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Fields("cedar beds oil spring shed door compost water frost gate pond soil apple pear plum hedge path bench rake hoe seed bulb lawn moss fern ivy rose mint sage thyme basil leek bean pea kale chard onion garlic squash")
	garden := memory.Scope{Kind: "project", ID: "garden"}
	began := time.Now()
	var prev string
	for i := range records {
		pick := func(k int) string { return words[(i*k+k)%len(words)] }
		w := memory.Write{Kind: "fact", Summary: fmt.Sprintf("Garden note %d: %s %s %s", i, pick(3), pick(7), pick(11)),
			Body:  strings.Repeat(fmt.Sprintf("The garden's %s by the %s, with %s and %s. ", pick(5), pick(13), pick(17), pick(19)), 80)[:2048],
			Basis: "observation", Reason: "Synthetic", Scope: &garden}
		// Records after the first 448 each link to the one before, so
		// exactly 448 have no link either way.
		if i > unlinked {
			w.Links = []memory.LinkWrite{{To: prev, Type: "see-also"}}
		}
		r, err := m.Typed().Remember(w)
		if err != nil {
			t.Fatal(err)
		}
		prev = r.RecordID
	}
	m.Close()
	t.Logf("seeded %d records in %v", records, time.Since(began))

	s, h := servedUnstarted(t, droidConfig(t, sig))
	g := s.signets["/mcp"]
	agent := connect(t, h, "/mcp", writeToken)
	status := func() map[string]any { return okResult(t, agent, "signet_status", map[string]any{}) }
	links := status()["links"].(map[string]any)
	if links["unlinked"] != float64(unlinked) {
		t.Fatalf("links: %v", links)
	}
	began = time.Now()
	n, err := g.queueLinks(context.Background(), false)
	took := time.Since(began)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("load %s; the backfill queued %d jobs for %d records in %v (%v a record); each candidate query matched all %d records", loadAverage(), n, unlinked, took, took/unlinked, records)
	var times []time.Duration
	for range 40 {
		began := time.Now()
		status()
		times = append(times, time.Since(began))
	}
	slices.Sort(times)
	t.Logf("load %s; signet_status on %d records and %d link jobs: p50 %v, p95 %v", loadAverage(), records, n, times[len(times)/2], times[len(times)*95/100])
}
