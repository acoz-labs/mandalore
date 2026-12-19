package droid

// Built into a v3.8.0 checkout by bin/canvas-removal-fixture, never into
// this tree: after the memory half wrote the signet, it builds the boards'
// search pieces and runs v3.8.0's own findability queue, claim and report
// on it, so the fixture holds a finished job with a board label and a
// leased one naming board pieces (#441). v3.8.0 queues one findability job
// at a time, so a queued one can't stand beside the leased one. Synthetic.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

func TestWriteCanvasDroidFixture(t *testing.T) {
	dir := os.Getenv("MANDALORE_CANVAS_OUT")
	if dir == "" {
		t.Skip("MANDALORE_CANVAS_OUT is unset")
	}
	path := filepath.Join(dir, "signet.db")
	author := memory.Authorship{DeviceID: "device-laptop", Actor: "Example", Harness: "test"}
	m, err := memory.OpenServiceDB(path, author, memory.DBOptions{Via: signetdb.ViaMCP, LocalDir: filepath.Join(t.TempDir(), "local")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.FlushAllBoardText(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatal(err)
	}
	var tr Triggers
	now := time.Now().UTC()
	queue := func() {
		t.Helper()
		if err := tr.Scan(m); err != nil {
			t.Fatal(err)
		}
		q, err := tr.Queue(m, DefaultLimits, now)
		if err != nil {
			t.Fatal(err)
		}
		if q[TypeFindability] != 1 {
			t.Fatalf("queue at %s: %v", now, q)
		}
	}
	claim := func() (*Job, map[string]memory.Piece) {
		t.Helper()
		job, err := Claim(m, "droid-fixture", []string{TypeFindability}, DefaultLimits, now)
		if err != nil || job == nil {
			t.Fatalf("claim: %+v %v", job, err)
		}
		return job, pieces(job)
	}
	puckPiece := func(in map[string]memory.Piece) memory.Piece {
		t.Helper()
		for _, p := range in {
			if p.Class == "puck" {
				return p
			}
		}
		t.Fatalf("no puck piece in %v", in)
		return memory.Piece{}
	}
	// A finished job that labelled a board piece.
	queue()
	job, in := claim()
	p := puckPiece(in)
	drd, err := m.As(memory.Authorship{DeviceID: author.DeviceID, Actor: "Synthetic droid", Harness: "droid", JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	out, err := Report(drd, "droid-fixture", job.ID, []Action{{Kind: KindLabel, ItemID: p.ItemID, Label: "Pear beds and espalier"}}, DefaultLimits, now)
	if err != nil || len(out.Labels) != 1 {
		t.Fatalf("report: %+v %v", out, err)
	}
	ids["job:done"], ids["piece:labelled"] = job.ID, p.ItemID
	// A job a droid still holds: pieces offered more than a day ago come
	// round again.
	now = now.Add(FindabilityRest + time.Hour)
	queue()
	job, in = claim()
	puckPiece(in)
	ids["job:leased"] = job.ID
	raw, _ = json.MarshalIndent(ids, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "ids.json"), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
