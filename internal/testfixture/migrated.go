package testfixture

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// MigrateCheckout migrates a synthetic 2.x checkout into a new signet.db,
// as mandalore migrate from-2x maps and verifies a signet, and returns it as
// a server signet. Tests use it for content only 2.x could write, such as
// forks and move conflicts from two clones.
func MigrateCheckout(t testing.TB, root, deviceID string) ServerSignet {
	t.Helper()
	ctx := context.Background()
	src, err := memory.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	var device memory.Device
	raw, err := os.ReadFile(filepath.Join(root, "provenance", "devices", deviceID+".json"))
	if err != nil || json.Unmarshal(raw, &device) != nil {
		t.Fatalf("server device %s unreadable: %v", deviceID, err)
	}
	path := filepath.Join(t.TempDir(), "signet.db")
	created, err := signetdb.Create(ctx, path, signetdb.CreateInput{SignetID: src.Signet.ID, Migrated: true, Name: src.Signet.Name, DeviceID: deviceID, DeviceLabel: device.Label}, signetdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	created.Close()
	dst, err := memory.OpenDB(path, memory.DBOptions{Via: signetdb.ViaMigration})
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	id, err := dst.DB().StartMigration(ctx, src.Signet.Version, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := memory.ImportFrom2x(src, dst, id); err != nil {
		t.Fatal(err)
	}
	receipt, err := memory.Verify2x(src, dst, rand.New(rand.NewPCG(1, 2)))
	if err != nil || !receipt.OK {
		t.Fatalf("migrated fixture doesn't verify: %v %+v", err, receipt)
	}
	if err := dst.DB().FinishMigration(ctx, id, signetdb.MigrationVerified, receipt); err != nil {
		t.Fatal(err)
	}
	return ServerSignet{Database: path, SignetID: src.Signet.ID, DeviceID: deviceID}
}

// NewFormat2Checkout copies the released format 2 fixture into a new test
// directory and returns its root and its first device. Tests write a
// second clone's documents into it, then migrate it with MigrateCheckout.
func NewFormat2Checkout(t testing.TB) (root, device string) {
	t.Helper()
	root = filepath.Join(t.TempDir(), "signet")
	if err := os.CopyFS(root, os.DirFS(compatDir(twoXFixtures[0]))); err != nil {
		t.Fatal(err)
	}
	store, err := memory.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	devices, err := store.DeviceIDs()
	if err != nil || len(devices) == 0 {
		t.Fatal("fixture has no device", err)
	}
	return root, devices[0]
}
