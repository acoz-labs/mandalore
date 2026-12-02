//go:build race

package memory

// raceEnabled skips the write-scaling guards under the race detector: they
// are single-goroutine, took about 140 s of the package's race run, and run
// on a plain build in bin/ci's own step.
const raceEnabled = true
