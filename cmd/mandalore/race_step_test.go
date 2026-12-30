package main

import (
	"testing"

	"github.com/acoz-labs/mandalore/internal/racesteps"
)

// bin/ci's race steps for this package run each test once (#508).
func TestRaceStepSplitsThisPackage(t *testing.T) {
	racesteps.Check(t, "cmd/mandalore")
}
