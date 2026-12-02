package memory

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestVisibilityServiceWithdrawRestoreAndStaleDecisions(t *testing.T) {
	old := fixtureStore(t)
	r := revision("revision-first")
	if err := old.Put(r); err != nil {
		t.Fatal(err)
	}
	s := visibilityStore(t, old)
	service, err := OpenService(s.Root, r.Authorship)
	if err != nil {
		t.Fatal(err)
	}
	h, err := service.VisibilityHistory(r.RecordID, 0, 10)
	if err != nil || h.State.State != "visible" || len(h.Events.Items) != 0 {
		t.Fatal(h, err)
	}
	in := VisibilityWrite{RecordID: r.RecordID, ContentHeads: h.State.ContentHeads, VisibilityHeads: h.State.VisibilityHeads, Reason: "Stop recalling this evidence"}
	w, err := service.ChangeVisibility(context.Background(), "withdraw", in)
	if err != nil || !w.DurableLocally || w.State.State != "withdrawn" || w.Synchronization != "not-requested" {
		t.Fatal(w, err)
	}
	if p, err := service.Recall("", &r.Scope, 5, 8192); err != nil || len(p.Current) != 0 {
		t.Fatal(p, err)
	}
	if stale, err := service.ChangeVisibility(context.Background(), "restore", in); !errors.Is(err, ErrStaleHeads) || stale.WriteMayHaveOccurred {
		t.Fatal("stale restore accepted", stale, err)
	}
	h, err = service.VisibilityHistory(r.RecordID, 0, 10)
	if err != nil || len(h.Events.Items) != 1 || h.Events.Items[0].ID != w.EventID || h.Events.Items[0].Authorship != r.Authorship {
		t.Fatal(h, err)
	}
	in.ContentHeads, in.VisibilityHeads = h.State.ContentHeads, h.State.VisibilityHeads
	in.Reason = "Explicitly restore current evidence"
	restored, err := service.ChangeVisibility(context.Background(), "restore", in)
	if err != nil || !restored.DurableLocally || restored.State.State != "visible" {
		t.Fatal(restored, err)
	}
	if p, err := service.Recall("", &r.Scope, 5, 8192); err != nil || len(p.Current) != 1 {
		t.Fatal(p, err)
	}
	if history, err := service.History(r.RecordID); err != nil || len(history) != 1 {
		t.Fatal("visibility rewrote content", history, err)
	}
}

func TestVisibilityServiceRefusesLegacyInvalidAndCanceledWrites(t *testing.T) {
	old := fixtureStore(t)
	r := revision("revision-first")
	if err := old.Put(r); err != nil {
		t.Fatal(err)
	}
	service, err := OpenService(old.Root, r.Authorship)
	if err != nil {
		t.Fatal(err)
	}
	in := VisibilityWrite{RecordID: r.RecordID, ContentHeads: []string{r.ID}, VisibilityHeads: []string{}, Reason: "Explicit decision"}
	if got, err := service.ChangeVisibility(context.Background(), "withdraw", in); !errors.Is(err, ErrVisibilityUpgradeRequired) || got.WriteMayHaveOccurred {
		t.Fatal(got, err)
	}
	s := visibilityStore(t, old)
	service, err = OpenService(s.Root, r.Authorship)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := service.ChangeVisibility(ctx, "withdraw", in); !errors.Is(err, context.Canceled) || got.WriteMayHaveOccurred {
		t.Fatal(got, err)
	}
	for _, bad := range []VisibilityWrite{
		{RecordID: r.RecordID, ContentHeads: []string{r.ID}, Reason: "Missing explicit visibility heads"},
		{RecordID: r.RecordID, ContentHeads: []string{r.ID, r.ID}, VisibilityHeads: []string{}, Reason: "Duplicate heads"},
		{RecordID: "record-missing", ContentHeads: []string{r.ID}, VisibilityHeads: []string{}, Reason: "Wrong record"},
	} {
		if got, err := service.ChangeVisibility(context.Background(), "withdraw", bad); err == nil || got.WriteMayHaveOccurred {
			t.Fatal(got, err)
		}
	}
	h, err := service.VisibilityHistory(r.RecordID, 0, 10)
	if err != nil || len(h.Events.Items) != 0 {
		t.Fatal("rejected operation wrote event", h, err)
	}
}

func TestVisibilityPublicationFailureAndLateCancellationRemainInspectable(t *testing.T) {
	for _, mode := range []string{"ambiguous-publication", "late-cancellation"} {
		t.Run(mode, func(t *testing.T) {
			old := fixtureStore(t)
			r := revision("revision-first")
			if err := old.Put(r); err != nil {
				t.Fatal(err)
			}
			s := visibilityStore(t, old)
			service, err := OpenService(s.Root, r.Authorship)
			if err != nil {
				t.Fatal(err)
			}
			in := VisibilityWrite{RecordID: r.RecordID, ContentHeads: []string{r.ID}, VisibilityHeads: []string{}, Reason: "Explicit decision"}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			got, err := service.changeVisibility(ctx, "", "withdraw", in, func(path string, value any) error {
				if err := writeNewJSON(path, value); err != nil {
					return err
				}
				if mode == "late-cancellation" {
					cancel()
					return nil
				}
				return errors.New("synthetic interruption after publication")
			}, service.store.WithExclusiveLock)
			if err == nil || !got.WriteMayHaveOccurred || got.EventID == "" || got.DurableLocally != (mode == "late-cancellation") {
				t.Fatal(got, err)
			}
			h, err := service.VisibilityHistory(r.RecordID, 0, 10)
			if err != nil || len(h.Events.Items) != 1 || h.Events.Items[0].ID != got.EventID || h.State.State != "withdrawn" {
				t.Fatal(h, err)
			}
			if retried, err := service.ChangeVisibility(context.Background(), "withdraw", in); !errors.Is(err, ErrStaleHeads) || retried.WriteMayHaveOccurred {
				t.Fatal("blind retry wrote again", retried, err)
			}
		})
	}
}

func TestVisibilityRestoreCannotIgnoreNewContent(t *testing.T) {
	old := fixtureStore(t)
	r := revision("revision-first")
	if err := old.Put(r); err != nil {
		t.Fatal(err)
	}
	s := visibilityStore(t, old)
	service, err := OpenService(s.Root, r.Authorship)
	if err != nil {
		t.Fatal(err)
	}
	in := VisibilityWrite{RecordID: r.RecordID, ContentHeads: []string{r.ID}, VisibilityHeads: []string{}, Reason: "Explicit decision"}
	w, err := service.ChangeVisibility(context.Background(), "withdraw", in)
	if err != nil {
		t.Fatal(err)
	}
	in.VisibilityHeads = w.State.VisibilityHeads
	next := revision("revision-correction", r.ID)
	if err := s.Put(next); err != nil {
		t.Fatal(err)
	}
	if got, err := service.ChangeVisibility(context.Background(), "restore", in); !errors.Is(err, ErrStaleHeads) || got.WriteMayHaveOccurred {
		t.Fatal("restored unseen correction", got, err)
	}
	if p, err := service.Recall("", &r.Scope, 5, 8192); err != nil || len(p.Current) != 0 {
		t.Fatal("correction restored withdrawn record", p, err)
	}
	h, err := service.VisibilityHistory(r.RecordID, 0, 10)
	if err != nil || len(h.Events.Items) != 1 || len(h.State.ContentHeads) != 1 || h.State.ContentHeads[0] != next.ID {
		t.Fatal(h, err)
	}
	in.ContentHeads = h.State.ContentHeads
	if got, err := service.ChangeVisibility(context.Background(), "restore", in); err != nil || !got.DurableLocally || got.State.State != "visible" {
		t.Fatal(got, err)
	}
}

// A withdraw under a key happens once: a retry returns the first receipt,
// even though the decision changed the heads it names; a changed retry, the
// key on restore, and the key of another kind of write are all refused, and
// so is the withdraw's key on a save.
func TestChangeVisibilityIdempotent(t *testing.T) {
	s := sqliteService(t)
	ctx := context.Background()
	r, err := s.RememberIdempotent("save-key", Write{Kind: "fact", Summary: "Synthetic fact", Body: "Synthetic body.", Basis: "user-direction", Reason: "Synthetic test"})
	if err != nil {
		t.Fatal(err)
	}
	in := VisibilityWrite{RecordID: r.RecordID, ContentHeads: []string{r.ID}, VisibilityHeads: []string{}, Reason: "Withdrawn in a test"}
	first, err := s.ChangeVisibilityIdempotent(ctx, "withdraw-key", "withdraw", in)
	if err != nil || first.EventID == "" || !first.DurableLocally || first.State == nil {
		t.Fatalf("first: %+v %v", first, err)
	}
	again, err := s.ChangeVisibilityIdempotent(ctx, "withdraw-key", "withdraw", in)
	if err != nil || again.EventID != first.EventID || !again.DurableLocally || again.Notice != first.Notice {
		t.Fatalf("retry: %+v %v", again, err)
	}
	changed := in
	changed.Reason = "Another reason"
	for name, call := range map[string]func() error{
		"changed retry": func() error {
			_, err := s.ChangeVisibilityIdempotent(ctx, "withdraw-key", "withdraw", changed)
			return err
		},
		"key on restore": func() error { _, err := s.ChangeVisibilityIdempotent(ctx, "withdraw-key", "restore", in); return err },
		"a save's key":   func() error { _, err := s.ChangeVisibilityIdempotent(ctx, "save-key", "withdraw", in); return err },
		"the key on a save": func() error {
			_, err := s.RememberIdempotent("withdraw-key", Write{Kind: "fact", Summary: "Other", Body: "Other.", Basis: "user-direction", Reason: "r"})
			return err
		},
	} {
		if err := call(); !errors.Is(err, ErrRequestMismatch) {
			t.Errorf("%s: %v", name, err)
		}
	}
	h, err := s.VisibilityHistory(r.RecordID, 0, 50)
	if err != nil || len(h.Events.Items) != 1 {
		t.Fatalf("decisions stored: %+v %v", h.Events.Items, err)
	}
}

// A 2.x tool's write and a 3.0 tool's are different requests: the same key
// and input through the typed service is a conflict, never a replay.
func TestTypedWritesAreAnotherGeneration(t *testing.T) {
	s := sqliteService(t)
	w := Write{Kind: "fact", Summary: "Synthetic fact", Body: "Synthetic body.", Basis: "user-direction", Reason: "Synthetic test"}
	if _, err := s.RememberIdempotent("shared-key", w); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Typed().RememberIdempotent("shared-key", w); !errors.Is(err, ErrRequestMismatch) {
		t.Fatalf("typed replay: %v", err)
	}
}

// A decision whose write fails late, after its receipt was written in the
// same transaction, leaves neither: the retry finds no receipt to replay
// and decides afresh.
func TestFailedVisibilityLeavesNoReceipt(t *testing.T) {
	s := sqliteService(t)
	ctx := context.Background()
	r, err := s.RememberIdempotent("save-key", Write{Kind: "fact", Summary: "Synthetic fact", Body: "Synthetic body.", Basis: "user-direction", Reason: "Synthetic test"})
	if err != nil {
		t.Fatal(err)
	}
	db := s.store.db.db.Writer()
	if _, err := db.Exec("CREATE TRIGGER fail_visibility BEFORE INSERT ON visibility_events BEGIN SELECT RAISE(ABORT, 'synthetic late failure'); END"); err != nil {
		t.Fatal(err)
	}
	in := VisibilityWrite{RecordID: r.RecordID, ContentHeads: []string{r.ID}, VisibilityHeads: []string{}, Reason: "Withdrawn in a test"}
	if _, err := s.ChangeVisibilityIdempotent(ctx, "withdraw-key", "withdraw", in); err == nil || !strings.Contains(err.Error(), "synthetic late failure") {
		t.Fatalf("the forced failure: %v", err)
	}
	var receipts int
	if err := db.QueryRow("SELECT count(*) FROM requests WHERE tool = 'visibility'").Scan(&receipts); err != nil || receipts != 0 {
		t.Fatalf("receipts left: %d %v", receipts, err)
	}
	if _, err := db.Exec("DROP TRIGGER fail_visibility"); err != nil {
		t.Fatal(err)
	}
	got, err := s.ChangeVisibilityIdempotent(ctx, "withdraw-key", "withdraw", in)
	if err != nil || got.EventID == "" {
		t.Fatalf("retry: %+v %v", got, err)
	}
	h, err := s.VisibilityHistory(r.RecordID, 0, 50)
	if err != nil || len(h.Events.Items) != 1 || h.Events.Items[0].ID != got.EventID {
		t.Fatalf("decisions: %+v %v", h.Events.Items, err)
	}
}
