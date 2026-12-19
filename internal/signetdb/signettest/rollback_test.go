package signettest

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// A new signet rolled back to each earlier step is at that step, and the
// next open upgrades it to exactly the schema a new signet has, keeping
// its rows.
func TestRollBackThenUpgradeGivesTheLatestSchema(t *testing.T) {
	ctx := context.Background()
	fresh := filepath.Join(t.TempDir(), "fresh.db")
	s, err := signetdb.Create(ctx, fresh, signetdb.CreateInput{Name: "Example", DeviceID: "device-test", DeviceLabel: "Test"}, signetdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := schema(t, s.Reader())
	s.Close()
	for step := 1; step < len(signetdb.Kind.Steps); step++ {
		path := filepath.Join(t.TempDir(), "signet.db")
		s, err := signetdb.Create(ctx, path, signetdb.CreateInput{Name: "Example", DeviceID: "device-test", DeviceLabel: "Test"}, signetdb.Options{})
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		RollBack(t, path, step)
		raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		var version, devices int
		if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != step {
			t.Fatalf("step %d: rolled back to %d (%v)", step, version, err)
		}
		raw.Close()
		s, err = signetdb.Open(ctx, path, signetdb.Options{})
		if err != nil {
			t.Fatalf("step %d: upgrading: %v", step, err)
		}
		if got := schema(t, s.Reader()); !sameSchema(got, want) {
			t.Errorf("step %d: the upgraded schema isn't a new signet's", step)
		}
		if err := s.Reader().QueryRow("SELECT count(*) FROM devices WHERE device_id = 'device-test'").Scan(&devices); err != nil || devices != 1 {
			t.Errorf("step %d: the device row didn't survive (%d, %v)", step, devices, err)
		}
		s.Close()
	}
}
