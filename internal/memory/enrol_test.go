package memory

import (
	"errors"
	"os"
	"testing"
)

// A device is put back under the ID the caller keeps, once, and one that is
// there keeps its label and time, with nothing written (#511).
func TestEnrollClientDeviceSkipsOneThatIsThere(t *testing.T) {
	store := newDB(t, "signet-enrol")
	s := &Service{store: store}
	row := func() (label string, at int64, writes int) {
		t.Helper()
		if err := store.DB().Reader().QueryRow("SELECT label, enrolled_at, (SELECT count(*) FROM writes) FROM devices WHERE device_id = 'device-lost'").Scan(&label, &at, &writes); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := s.EnrollClientDevice("device-lost", "First"); err != nil {
		t.Fatal(err)
	}
	label, at, writes := row()
	if err := s.EnrollClientDevice("device-lost", "Second"); err != nil {
		t.Fatal(err)
	}
	if l, a, w := row(); label != "First" || l != label || a != at || w != writes {
		t.Errorf("the second enrolment left %q, %d, %d writes; want %q, %d, %d", l, a, w, label, at, writes)
	}
	for id, label := range map[string]string{"": "Label", "not an ID": "Label", "device-blank": " "} {
		if err := s.EnrollClientDevice(id, label); err == nil {
			t.Errorf("enrolled %q as %q", id, label)
		}
	}
}

// Only a lookup that found no row says the device is unknown.
func TestUnknownDeviceIsOnlyAMissingRow(t *testing.T) {
	store := newDB(t, "signet-enrol")
	s := &Service{store: store}
	as := func(device string) error {
		_, err := s.As(Authorship{DeviceID: device, Actor: "Owner", Harness: "test"})
		return err
	}
	if err := as("device-lost"); !errors.Is(err, ErrUnknownDevice) || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a missing device: %v", err)
	}
	if err := as("not an ID"); err == nil || errors.Is(err, ErrUnknownDevice) {
		t.Errorf("an invalid ID: %v", err)
	}
	if _, err := store.DB().Writer().Exec("INSERT INTO devices (device_id, label) VALUES ('device-blank', ' ')"); err != nil {
		t.Fatal(err)
	}
	if err := as("device-blank"); !errors.Is(err, ErrInvalidDevice) || errors.Is(err, ErrUnknownDevice) {
		t.Errorf("a damaged device: %v", err)
	}
	if _, err := store.DB().Writer().Exec("ALTER TABLE devices RENAME TO hidden"); err != nil {
		t.Fatal(err)
	}
	if err := as("device-lost"); err == nil || errors.Is(err, ErrUnknownDevice) || errors.Is(err, ErrInvalidDevice) {
		t.Errorf("a failed read: %v", err)
	}
}
