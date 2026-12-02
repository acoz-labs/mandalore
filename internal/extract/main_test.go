package extract

import (
	"os"
	"regexp"
	"slices"
	"testing"
	"unicode"
)

// testBuild is the build string the test binary answers to as a child.
const testBuild = "extract-test"

// cacheDir keeps PDFium's compiled code for every test in this run.
var cacheDir string

// The test binary is also the extraction child: started as `<binary>
// extract` it serves one request, and as `<binary> extract-fake MODE` it
// misbehaves on purpose, so the parent's bounds can be shown.
func TestMain(m *testing.M) {
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "extract":
			os.Exit(Child(os.Stdin, os.Stdout, testBuild))
		case "extract-fake":
			os.Exit(fakeChild(os.Args[2]))
		}
	}
	dir, err := os.MkdirTemp("", "extract-cache-")
	if err != nil {
		panic(err)
	}
	cacheDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// testRunner runs this test binary as the child.
func testRunner(t *testing.T) *Runner {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRunner(exe, testBuild, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// plainOnly are the tests that skip under the race detector: they parse
// real PDFs through PDFium, whose compiler takes minutes when the race
// detector instruments it, and run no goroutines of their own. bin/ci
// runs them on a plain build; TestPlainStepRunsThePlainOnlyTests checks
// that it does.
var plainOnly = []string{"TestPageSet", "TestHeldOutPages", "TestHostileInputsEndWithinBounds", "TestRunnerExtractsEachType"}

func plainBuildOnly(t *testing.T) {
	t.Helper()
	if !slices.Contains(plainOnly, t.Name()) {
		t.Fatalf("%s skips under -race but isn't in plainOnly", t.Name())
	}
	if raceEnabled {
		t.Skip("parses PDFs through PDFium; bin/ci runs it on a plain build")
	}
}

func TestPlainStepRunsThePlainOnlyTests(t *testing.T) {
	ci, err := os.ReadFile("../../bin/ci")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`go test -count=1 -run '([^']+)' \./internal/extract/`).FindSubmatch(ci)
	if m == nil {
		t.Fatal("bin/ci has no plain-build step for internal/extract")
	}
	re := regexp.MustCompile(string(m[1]))
	for _, name := range plainOnly {
		if !re.MatchString(name) {
			t.Errorf("bin/ci's plain-build step doesn't run %s", name)
		}
	}
}

// words counts the words of s for scoring: runs of letters, digits and
// marks, lowercased, with each Han and kana character a word of its own.
func words(s string) map[string]int {
	m := map[string]int{}
	var cur []rune
	add := func() {
		if len(cur) > 0 {
			m[string(cur)]++
			cur = cur[:0]
		}
	}
	for _, r := range s {
		switch {
		case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana):
			add()
			m[string(r)]++
		case unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r):
			cur = append(cur, unicode.ToLower(r))
		default:
			add()
		}
	}
	add()
	return m
}

// score is word-level precision and recall of got against want.
func score(got, want string) (precision, recall float64) {
	g, w := words(got), words(want)
	var gn, wn, both int
	for k, n := range g {
		gn += n
		both += min(n, w[k])
	}
	for _, n := range w {
		wn += n
	}
	if gn == 0 || wn == 0 {
		return 0, 0
	}
	return float64(both) / float64(gn), float64(both) / float64(wn)
}
