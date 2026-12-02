package memory

import "testing"

// A save landing while CheckDB runs doesn't show as a mismatch: the check
// reads one snapshot (#347's bin/ci failure).
func TestCheckDBReadsOneSnapshot(t *testing.T) {
	s := sqliteService(t).Typed()
	if _, err := s.RememberIdempotent("snapshot-save-0001", validWrite()); err != nil {
		t.Fatal(err)
	}
	wrote := false
	checkBetweenReads = func() {
		if wrote {
			return
		}
		wrote = true
		w := validWrite()
		w.Summary = "Saved during the check"
		if _, err := s.RememberIdempotent("snapshot-save-0002", w); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { checkBetweenReads = func() {} })
	check, err := CheckDB(s.Root())
	if err != nil || !wrote || !check.OK() {
		t.Fatalf("a save during the check: %+v %v", check, err)
	}
}
