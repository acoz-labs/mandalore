//go:build race

package sanitize

// raceEnabled says the race detector is on: it slows the parser about
// tenfold, so the bounds test checks time only on a plain build.
const raceEnabled = true
