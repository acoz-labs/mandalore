//go:build !race

package server

import "testing"

const raceEnabled = false

// plainBuildOnly does nothing on a plain build (see race_test.go).
func plainBuildOnly(*testing.T) {}

// plainSkippedNames is empty on a plain build: nothing is skipped.
func plainSkippedNames() []string { return nil }
