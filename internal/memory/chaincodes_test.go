package memory

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

func capture(t *testing.T, s *Service, key string, w ChaincodeWrite) ChaincodeReceipt {
	t.Helper()
	r, err := s.SaveChaincodeIdempotent(key, w)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return r
}

func fetchedPage(url, body, text string) ChaincodeWrite {
	status := 200
	return ChaincodeWrite{Request: map[string]string{"url": url, "body": body}, Kind: "page", Title: "Hedge laying", Origin: "fetched", URL: &url, FinalURL: &url, Status: &status,
		MediaType: "text/html", Content: []byte(body), Text: &text}
}

// Captures are deduplicated by content; the same URL with other bytes is
// a new chain code; a removed chain code's bytes make a new one.
func TestChaincodeCaptureAndDeduplication(t *testing.T) {
	s := sqliteService(t).Typed()
	url := "https://example.com/hedges"
	a := capture(t, s, "cap-1", fetchedPage(url, "<p>Lay the hedge in winter</p>", "# Hedges\nLay the hedge in winter"))
	if !a.New || a.Deduplicated || !strings.HasPrefix(a.ChaincodeID, "chc-") || a.TextBytes == 0 {
		t.Fatalf("first capture %+v", a)
	}
	again := capture(t, s, "cap-2", fetchedPage("https://example.org/mirror", "<p>Lay the hedge in winter</p>", "ignored"))
	if again.ChaincodeID != a.ChaincodeID || !again.Deduplicated || again.New {
		t.Fatalf("same bytes %+v", again)
	}
	changed := capture(t, s, "cap-3", fetchedPage(url, "<p>Lay the hedge in late winter</p>", "Lay the hedge in late winter"))
	if changed.ChaincodeID == a.ChaincodeID || !changed.New {
		t.Fatalf("same URL, new bytes %+v", changed)
	}
	view, err := s.GetChaincode(a.ChaincodeID, 10, 0, 4096)
	if err != nil || view.CaptureCount != 2 || len(view.Captures) != 2 || view.TextSource != "extracted" || !strings.Contains(*view.Text, "winter") {
		t.Fatalf("view %+v %v", view, err)
	}
	if !slices.Contains(view.SameURL, changed.ChaincodeID) {
		t.Fatalf("same URL list %v", view.SameURL)
	}
	if hits, err := s.SearchChaincodes("hedge winter", 10); err != nil || len(hits) != 2 || !strings.HasPrefix(hits[0].Where, "Hedge laying") {
		t.Fatalf("search %+v %v", hits, err)
	}
	// Remove the first: its bytes captured again make a new chain code.
	err = s.store.withLock(func() error {
		tx, err := s.store.db.writing()
		if err != nil {
			return err
		}
		if err := s.store.db.record(tx, s.author, s.writeTime()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(bg, "INSERT INTO chaincode_removals (chaincode_id, reason, write_id) VALUES (?, 'test', ?)", a.ChaincodeID, tx.WriteID); err != nil {
			return err
		}
		_, err = tx.ExecContext(bg, "DELETE FROM chaincode_text WHERE chaincode_id = ?", a.ChaincodeID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	fresh := capture(t, s, "cap-4", fetchedPage(url, "<p>Lay the hedge in winter</p>", "Lay the hedge in winter"))
	if fresh.ChaincodeID == a.ChaincodeID || !fresh.New {
		t.Fatalf("bytes of a removed chain code %+v", fresh)
	}
	// A replay returns the first receipt; changed input is a conflict.
	if r := capture(t, s, "cap-1", fetchedPage(url, "<p>Lay the hedge in winter</p>", "# Hedges\nLay the hedge in winter")); r.ChaincodeID != a.ChaincodeID {
		t.Fatalf("replay %+v", r)
	}
	if _, err := s.SaveChaincodeIdempotent("cap-1", fetchedPage(url, "<p>other</p>", "other")); !errors.Is(err, ErrRequestMismatch) {
		t.Fatalf("changed input: %v", err)
	}
	if types, _ := s.ItemTypes(a.ChaincodeID); len(types) != 1 || types[0] != "chaincode" {
		t.Fatalf("item types %v", types)
	}
	if check, err := CheckDB(s.Root()); err != nil || !check.OK() {
		t.Fatalf("check %+v %v", check, err)
	}
}

// An image's text is the agent's description, marked so; storage counts
// each live snapshot once.
func TestImageDescriptionAndStorage(t *testing.T) {
	s := sqliteService(t).Typed()
	desc := "A sketch of a laid hedge, pleachers at forty-five degrees."
	img := capture(t, s, "img-1", ChaincodeWrite{Request: "img-1", Kind: "image", Title: "Hedge sketch", Origin: "supplied", MediaType: "image/png",
		Content: []byte("\x89PNG\r\n\x1a\nrest"), Text: &desc})
	view, err := s.GetChaincode(img.ChaincodeID, 10, 0, 4096)
	if err != nil || view.TextSource != "agent" || *view.Text != desc || !view.Captures[0].Claimed {
		t.Fatalf("image %+v %v", view, err)
	}
	capture(t, s, "img-2", ChaincodeWrite{Request: "img-2", Kind: "image", Title: "Same", Origin: "supplied", MediaType: "image/png", Content: []byte("\x89PNG\r\n\x1a\nrest")})
	if n, err := s.ChaincodeStorage(); err != nil || n != int64(len("\x89PNG\r\n\x1a\nrest")) {
		t.Fatalf("storage %d %v", n, err)
	}
	for _, bad := range []ChaincodeWrite{
		{Kind: "bookmark", Title: "x", Origin: "supplied", MediaType: "text/plain"},
		{Kind: "page", Title: "", Origin: "supplied", MediaType: "text/plain"},
		{Kind: "page", Title: "x", Origin: "fetched", MediaType: "text/plain"},
		{Kind: "page", Title: "x", Origin: "imported", MediaType: "text/plain"},
	} {
		if _, err := s.SaveChaincodeIdempotent("bad-"+bad.Kind+bad.Origin+bad.Title, bad); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}

// A capture's cost doesn't grow with the signet's chain codes: one in a
// signet of 2,000 costs at most 2× as much as in one of 100, new or
// deduplicated. Its queries read by index (TestItemQueriesUseTheirIndexes);
// single-goroutine, so it runs on a plain build in bin/ci's write-scaling
// step.
func TestChaincodeCaptureCostDoesNotGrowWithSignet(t *testing.T) {
	if raceEnabled {
		t.Skip("run on a plain build by bin/ci's write-scaling step")
	}
	sizes := []int{100, 2000}
	services := make([]*Service, len(sizes))
	for i, n := range sizes {
		s := scalingService(t).Typed()
		services[i] = s
		seedRecords(t, s, n/10)
		seedItems(t, s, n/10)
		for k := 0; k < n; k++ {
			url := fmt.Sprintf("https://example.com/seed/%d", k)
			capture(t, s, fmt.Sprintf("seed-cap-%06d", k), fetchedPage(url, fmt.Sprintf("<p>seed %d</p>", k), fmt.Sprintf("seed %d", k)))
		}
	}
	round := func(i, r int) {
		url := fmt.Sprintf("https://example.com/new/%d", r)
		capture(t, services[i], fmt.Sprintf("new-%d-%06d", i, r), fetchedPage(url, fmt.Sprintf("<p>new %d</p>", r), fmt.Sprintf("new %d", r)))
		capture(t, services[i], fmt.Sprintf("dup-%d-%06d", i, r), fetchedPage(url, fmt.Sprintf("<p>new %d</p>", r), "dup"))
	}
	for i := range services {
		for k := range 3 {
			round(i, 1000+k)
		}
	}
	const rounds, per = 9, 5
	each := make([][]time.Duration, len(sizes))
	for r := range rounds {
		for i := range services {
			start := time.Now()
			for k := range per {
				round(i, r*per+k)
			}
			each[i] = append(each[i], time.Since(start)/per)
		}
	}
	medians := make([]time.Duration, len(sizes))
	for i, d := range each {
		sort.Slice(d, func(a, b int) bool { return d[a] < d[b] })
		medians[i] = d[len(d)/2]
	}
	ratio := float64(medians[1]) / float64(medians[0])
	t.Logf("a capture at 2,000 chain codes costs %.2f× one at 100 (%s vs %s)", ratio, medians[1], medians[0])
	if ratio > 2 {
		t.Fatalf("a capture at 2,000 chain codes costs %.1f× one at 100 (%s vs %s)", ratio, medians[1], medians[0])
	}
}

// A replay is found before anything is fetched: the same request returns
// the first receipt, other input under the key is a conflict.
func TestReplayChaincode(t *testing.T) {
	s := sqliteService(t).Typed()
	w := fetchedPage("https://example.com/a", "<p>a</p>", "a")
	first := capture(t, s, "replay-1", w)
	got, ok, err := s.ReplayChaincode("replay-1", w.Request)
	if err != nil || !ok || got.ChaincodeID != first.ChaincodeID {
		t.Fatalf("replay %+v %v %v", got, ok, err)
	}
	if _, _, err := s.ReplayChaincode("replay-1", "other"); !errors.Is(err, ErrRequestMismatch) {
		t.Fatalf("other input: %v", err)
	}
	if _, ok, err := s.ReplayChaincode("replay-unused", w.Request); err != nil || ok {
		t.Fatalf("unused key: %v %v", ok, err)
	}
}
