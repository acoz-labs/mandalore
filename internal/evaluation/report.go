package evaluation

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
)

// SetSummary is one set's measures. Hook measures count questions whose
// expected record the per-prompt context injected first or in its first
// three; search measures count the same for explicit search, on the
// questions that measure it. Injections count questions with any context.
type SetSummary struct {
	Questions     int `json:"questions"`
	Answered      int `json:"answered"`
	HookTop1      int `json:"hook_top1"`
	HookTop3      int `json:"hook_top3"`
	SearchQueries int `json:"search_queries"`
	SearchTop1    int `json:"search_top1"`
	SearchTop3    int `json:"search_top3"`
	// FalseInjections counts injections on questions no record answers.
	FalseInjections int `json:"false_injections"`
	InjectedBytes   int `json:"injected_bytes"`
	// P95LatencyMS is the per-prompt context's 95th percentile; not part of
	// a baseline, because it depends on the machine.
	P95LatencyMS float64 `json:"p95_latency_ms,omitempty"`
}

// CurvePoint is one point of the hit-against-false-injection curve: over
// the run's answered questions, the share with the answer in the hook's
// top 3, and over the questions no record answers, the share injected.
// The rules gate has no threshold, so it gives one point; a gate with a
// score gives one per threshold.
type CurvePoint struct {
	Threshold          *float64 `json:"threshold"`
	HitRate            float64  `json:"hit_rate"`
	FalseInjectionRate float64  `json:"false_injection_rate"`
}

// Summary is summary.json.
type Summary struct {
	// SetSHA256 names the set file the question IDs refer to: an ID is a
	// position in that file, so an edited file renumbers later questions.
	SetSHA256    string `json:"set_sha256"`
	ModelVersion string `json:"model_version"`
	GateVersion  string `json:"gate_version"`
	// MeaningFallbacks counts queries a hybrid run ranked keyword-only
	// because the embedder failed them; 0 in a sound hybrid run.
	MeaningFallbacks int                   `json:"meaning_fallbacks"`
	HeldOut          bool                  `json:"held_out"`
	Sets             map[string]SetSummary `json:"sets"`
	Curve            []CurvePoint          `json:"curve"`
	Corrections      []Correction          `json:"corrections"`
}

// Summarize computes the per-set measures and the curve.
func Summarize(results []Result) map[string]SetSummary {
	sets := map[string]SetSummary{}
	latencies := map[string][]float64{}
	for _, r := range results {
		s := sets[r.Set]
		s.Questions++
		s.InjectedBytes += r.Bytes
		if r.Expect != "" {
			s.Answered++
			rank := RankOf(r.Context, r.Expect)
			s.HookTop1 += b2i(rank == 1)
			s.HookTop3 += b2i(rank >= 1 && rank <= 3)
		} else if r.Set != SetSession {
			// A scripted session's prompts aren't questions without an
			// answer; its measure is the bytes it injects.
			s.FalseInjections += b2i(r.Injected)
		}
		if r.Search != nil {
			s.SearchQueries++
			rank := RankOf(r.Search, r.Expect)
			s.SearchTop1 += b2i(rank == 1)
			s.SearchTop3 += b2i(rank >= 1 && rank <= 3)
		}
		sets[r.Set] = s
		latencies[r.Set] = append(latencies[r.Set], r.LatencyMS)
	}
	for name, s := range sets {
		s.P95LatencyMS = p95(latencies[name])
		sets[name] = s
	}
	return sets
}

// Curve is the run's one point for a gate without a threshold.
func Curve(sets map[string]SetSummary) []CurvePoint {
	var answered, hits, unanswered, injected int
	for name, s := range sets {
		answered += s.Answered
		hits += s.HookTop3
		if name != SetSession {
			unanswered += s.Questions - s.Answered
			injected += s.FalseInjections
		}
	}
	return []CurvePoint{{HitRate: ratio(hits, answered), FalseInjectionRate: ratio(injected, unanswered)}}
}

func ratio(n, d int) float64 {
	if d == 0 {
		return 0
	}
	return math.Round(float64(n)/float64(d)*10000) / 10000
}

func p95(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64{}, v...)
	sort.Float64s(s)
	return s[int(math.Ceil(0.95*float64(len(s))))-1]
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Compare lists every way a set in got does worse than the same set in
// baseline: fewer hook or search hits at top 1 or top 3, more false
// injections, or, for a set no record answers and the scripted session,
// more injected bytes. A set missing from got counts as worse; a set
// missing from baseline is skipped. An empty list means got meets or beats
// the baseline on every set.
func Compare(baseline, got map[string]SetSummary) []string {
	var worse []string
	names := make([]string, 0, len(baseline))
	for name := range baseline {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		b := baseline[name]
		g, ok := got[name]
		if !ok {
			worse = append(worse, name+": missing")
			continue
		}
		less := func(measure string, gv, bv int) {
			if gv < bv {
				worse = append(worse, fmt.Sprintf("%s: %s %d, v2.5.1 %d", name, measure, gv, bv))
			}
		}
		more := func(measure string, gv, bv int) {
			if gv > bv {
				worse = append(worse, fmt.Sprintf("%s: %s %d, v2.5.1 %d", name, measure, gv, bv))
			}
		}
		less("hook top-1", g.HookTop1, b.HookTop1)
		less("hook top-3", g.HookTop3, b.HookTop3)
		less("search top-1", g.SearchTop1, b.SearchTop1)
		less("search top-3", g.SearchTop3, b.SearchTop3)
		more("false injections", g.FalseInjections, b.FalseInjections)
		if b.Answered == 0 {
			more("injected bytes", g.InjectedBytes, b.InjectedBytes)
		}
	}
	return worse
}

// Correction is one line of a corrections log: a fix to a question's label
// found after a run. Only "label" corrections change scoring: they set the
// question's expected record (empty for "no record answers"). Other kinds
// are notes, kept and listed. A question ID is a position in one set file;
// a correction that names the file's SHA-256 is refused for any other file,
// so editing the set can't silently move a correction to another question.
type Correction struct {
	Date       string  `json:"date"`
	QuestionID string  `json:"question_id"`
	SetSHA256  string  `json:"set_sha256,omitempty"`
	Release    string  `json:"release"`
	Kind       string  `json:"kind"`
	Note       string  `json:"note"`
	Expect     *string `json:"expect,omitempty"`
	Applied    bool    `json:"applied"`
}

var day = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// ReadCorrections reads a corrections log, one JSON object per line. Any
// malformed line refuses the whole log, naming the line.
func ReadCorrections(path string) ([]Correction, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Correction
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for n := 1; sc.Scan(); n++ {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var c Correction
		d := json.NewDecoder(bytes.NewReader(line))
		d.DisallowUnknownFields()
		if err := d.Decode(&c); err != nil || d.More() {
			return nil, fmt.Errorf("corrections line %d: not one JSON object with known fields", n)
		}
		switch {
		case !day.MatchString(c.Date):
			return nil, fmt.Errorf("corrections line %d: date must be YYYY-MM-DD", n)
		case c.QuestionID == "" || c.Kind == "" || c.Release == "":
			return nil, fmt.Errorf("corrections line %d: question_id, release and kind are required", n)
		case c.Kind == "label" && c.Expect == nil:
			return nil, fmt.Errorf("corrections line %d: a label correction needs expect", n)
		case c.Kind != "label" && c.Expect != nil:
			return nil, fmt.Errorf("corrections line %d: only a label correction sets expect", n)
		case c.Applied:
			return nil, fmt.Errorf("corrections line %d: applied is set by the run, not the log", n)
		}
		out = append(out, c)
	}
	return out, sc.Err()
}

// ApplyCorrections relabels the questions being run before scoring. all is
// every question of the set, held-out ones included, and records are its
// record IDs. A correction naming a question the set doesn't have, a
// record it doesn't have, or another set file (setSHA256) refuses the run,
// so a typo can't pass silently. A correction for a question not being run
// (a held-out one on a tuning run) is listed, not applied. It returns the
// corrections with Applied set.
func ApplyCorrections(run, all []Question, records map[string]bool, setSHA256 string, corrections []Correction) ([]Question, []Correction, error) {
	known := map[string]bool{}
	for _, q := range all {
		known[q.ID] = true
	}
	index := map[string]int{}
	for i, q := range run {
		index[q.ID] = i
	}
	out := append([]Question{}, run...)
	listed := make([]Correction, 0, len(corrections))
	for _, c := range corrections {
		switch {
		case !known[c.QuestionID]:
			return nil, nil, fmt.Errorf("correction for unknown question %q", c.QuestionID)
		case c.SetSHA256 != "" && c.SetSHA256 != setSHA256:
			return nil, nil, fmt.Errorf("correction for %q names another set file", c.QuestionID)
		case c.Expect != nil && *c.Expect != "" && !records[*c.Expect]:
			return nil, nil, fmt.Errorf("correction for %q expects unknown record %q", c.QuestionID, *c.Expect)
		}
		if i, ok := index[c.QuestionID]; ok && c.Kind == "label" {
			out[i].Expect = *c.Expect
			c.Applied = true
		}
		listed = append(listed, c)
	}
	return out, listed, nil
}

// ErrInsideRepository refuses an output directory inside a Git worktree or
// repository.
var ErrInsideRepository = errors.New("the output directory is inside a Git worktree or repository; write evaluation results outside any repository")

// CheckOutputDir refuses an output directory that is, or is inside, any
// Git worktree or bare repository, whatever its remotes, after resolving
// symlinks; and one that exists and isn't empty.
func CheckOutputDir(dir string) error {
	resolved, err := resolveOutputDir(dir, 0)
	if err != nil {
		return err
	}
	for d := resolved; ; d = filepath.Dir(d) {
		if isRepository(d) {
			return ErrInsideRepository
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	entries, err := os.ReadDir(resolved)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case len(entries) > 0:
		return errors.New("the output directory exists and isn't empty")
	}
	return nil
}

// resolveOutputDir is the real absolute path dir names, whether or not it
// exists yet: ".." is resolved as text, existing symlinks are resolved, and
// a dangling symlink is followed to where it points.
func resolveOutputDir(dir string, depth int) (string, error) {
	if depth > 40 {
		return "", errors.New("the output directory's symlinks don't resolve")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	// Find the deepest existing ancestor; rest is what doesn't exist yet.
	existing, rest := abs, ""
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
	if info, err := os.Lstat(existing); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if _, err := os.Stat(existing); err != nil {
			// A symlink whose target doesn't exist yet: follow it.
			target, err := os.Readlink(existing)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(target) {
				// The OS reads a relative target from the link's real
				// directory, which may itself sit behind a symlink.
				dir, err := filepath.EvalSymlinks(filepath.Dir(existing))
				if err != nil {
					return "", err
				}
				target = filepath.Join(dir, target)
			}
			return resolveOutputDir(filepath.Join(target, rest), depth+1)
		}
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, rest), nil
}

// isRepository reports whether d holds a worktree's .git (a directory, or
// a file for a linked worktree or submodule), or is a bare repository.
func isRepository(d string) bool {
	if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
		return true
	}
	head, err := os.Stat(filepath.Join(d, "HEAD"))
	if err != nil || !head.Mode().IsRegular() {
		return false
	}
	for _, sub := range []string{"objects", "refs"} {
		if info, err := os.Stat(filepath.Join(d, sub)); err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

// Write checks dir and writes summary.json and questions.jsonl into it,
// creating it if needed, readable by the owner only. It checks the path it
// creates (".." is resolved as text first, so a symlink before it can't
// redirect the directory; a dangling symlink is followed to its target),
// then checks again where the created directory actually is before
// writing.
func Write(dir string, summary Summary, results []Result) error {
	// Create the directory where dir really points, so a dangling symlink
	// gets its target created rather than failing on the link itself.
	dir, err := resolveOutputDir(dir, 0)
	if err != nil {
		return err
	}
	if err := CheckOutputDir(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return err
	}
	if err := CheckOutputDir(dir); err != nil {
		return err
	}
	data, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	if err := writeNew(filepath.Join(dir, "summary.json"), append(data, '\n')); err != nil {
		return err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, r := range results {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return writeNew(filepath.Join(dir, "questions.jsonl"), b.Bytes())
}

func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s exists", filepath.Base(path))
		}
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
