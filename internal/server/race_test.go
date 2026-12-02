//go:build race

package server

import "testing"

const raceEnabled = true

// plainBuildOnly skips a test under the race detector. It marks the
// deterministic, single-goroutine tests (the public evaluation, the
// calibration sets, the latency measurements) that bin/ci runs in its own
// plain-build step: under -race they took about 220 s of internal/server's
// 600 s and exercised no concurrency the server-level tests don't
// (docs/repository.md).
func plainBuildOnly(t *testing.T) {
	t.Helper()
	t.Skip("run on a plain build by bin/ci's plain step; single-goroutine, and slow under the race detector")
}
