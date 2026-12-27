package server

// #476 made ranking faster with no change to any answer. This file
// compares this tree's answers on a generated synthetic signet with those
// of ba2254d9, the main commit before the change: bin/context-golden-476
// copies this file, unchanged, into a ba2254d9 worktree and runs
// TestRecordSpeedGolden there, so it uses only code ba2254d9 has.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
)

const goldenSpeed = "testdata/context-speed-from-ba2254d9.golden"

// speedStems are made-up prose words, at least four lowercase letters, so
// the inflection fallback reaches them; the records use them bare, and
// prompts sometimes only inflected.
var speedStems = func() []string {
	syllables := []string{"ka", "lo", "ver", "min", "tor", "sal", "pe", "dri", "mon", "ul", "fen", "gra", "bel", "ost", "quin", "ra", "sto", "vi", "nel", "har"}
	r := rand.New(rand.NewPCG(476, 10))
	seen := map[string]bool{}
	var out []string
	for len(out) < 900 {
		w := ""
		for range 2 + r.IntN(2) {
			w += syllables[r.IntN(len(syllables))]
		}
		if len(w) >= 4 && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}()

var (
	// speedEnglish are English words the records inflect too.
	speedEnglish = strings.Fields("deploy cache build release backup schedule rotate migrate index query render compile test review merge branch commit token mirror garden cedar planter harvest editor theme keyboard monitor router printer kettle bicycle invoice ledger evening even need make will other them")
	// speedGeneric are generic words (memory.IsGenericWord) and their
	// plurals.
	speedGeneric = strings.Fields("day days week weeks hour hours number percent kind kinds rule rules part parts name names year years")
	speedNames   = strings.Fields("Beacon Relay Orion Vega Lumen Tarn")
	speedOdd     = strings.Fields("café naïve über 東京 résumé straße v1.2.3 v4.0 api-v2 core_db x86-64 2026-12-01 #42 50%")
	speedGlue    = strings.Fields("the and with for what when which how is are was a to of in on should could would we i")
)

// speedWord draws one word as records and prompts write them.
func speedWord(r *rand.Rand, inflect bool) string {
	switch x := r.IntN(100); {
	case x < 45:
		w := speedStems[r.IntN(len(speedStems))]
		if inflect {
			w += []string{"", "s", "es", "ed", "ing", "d"}[r.IntN(6)]
		}
		return w
	case x < 70:
		w := speedEnglish[r.IntN(len(speedEnglish))]
		switch r.IntN(5) {
		case 0:
			return w + "s"
		case 1:
			if strings.HasSuffix(w, "e") {
				return w + "d"
			}
			return w + "ed"
		case 2:
			return strings.TrimSuffix(w, "e") + "ing"
		}
		return w
	case x < 77:
		return speedGeneric[r.IntN(len(speedGeneric))]
	case x < 82:
		return speedNames[r.IntN(len(speedNames))]
	case x < 88:
		return speedOdd[r.IntN(len(speedOdd))]
	}
	return speedGlue[r.IntN(len(speedGlue))]
}

func speedText(r *rand.Rand, words int, inflect bool) string {
	var b strings.Builder
	for i := range words {
		if i > 0 {
			b.WriteString([]string{" ", " ", " ", " ", ", ", ". ", "? ", " (", ") ", "; ", ": ", " - "}[r.IntN(12)])
		}
		w := speedWord(r, inflect)
		if r.IntN(10) == 0 {
			first, size := utf8.DecodeRuneInString(w)
			w = strings.ToUpper(string(first)) + w[size:]
		}
		b.WriteString(w)
	}
	return b.String()
}

// speedSet is the generated signet: plain records in several scopes and
// kinds, some with a history; decisions and preferences on one subject in
// families whose summaries differ by inflections (newer-first placement);
// and identical pairs, which tie exactly and order by revision ID.
func speedSet(t *testing.T) *evaluation.Set {
	t.Helper()
	r := rand.New(rand.NewPCG(476, 11))
	type version struct {
		Summary    string `json:"summary"`
		Body       string `json:"body"`
		RecordedAt string `json:"recorded_at"`
	}
	type record struct {
		Record  string            `json:"record"`
		Kind    string            `json:"kind"`
		Scope   map[string]string `json:"scope"`
		History []version         `json:"history,omitempty"`
		version
	}
	at := func(i int) string {
		return fmt.Sprintf("2026-%02d-%02dT%02d:%02d:00Z", 1+i/600%12, 1+i/24%28, i%24, i*7%60)
	}
	scope := func() map[string]string {
		if r.IntN(8) == 0 {
			return map[string]string{"kind": "signet", "id": "signet"}
		}
		return map[string]string{"kind": []string{"project", "account", "task"}[r.IntN(3)], "id": fmt.Sprintf("scope-%02d", r.IntN(8))}
	}
	kinds := []string{"fact", "decision", "preference", "procedure", "project-state", "entity", "commitment", "research-claim"}
	var records []record
	add := func(kind string, sc map[string]string, v version) {
		records = append(records, record{Record: fmt.Sprintf("record-speed-%04d", len(records)), Kind: kind, Scope: sc, version: v})
	}
	for i := range 300 {
		add(kinds[r.IntN(len(kinds))], scope(), version{speedText(r, 2+r.IntN(7), false), speedText(r, 10+r.IntN(110), false), at(i)})
		if r.IntN(10) == 0 {
			records[len(records)-1].History = []version{{speedText(r, 3, false), speedText(r, 20, false), at(i - 1)}}
		}
	}
	for f := range 30 {
		kind, sc := []string{"decision", "preference"}[f%2], scope()
		subject := []string{speedStems[r.IntN(len(speedStems))], speedEnglish[r.IntN(len(speedEnglish))], speedStems[r.IntN(len(speedStems))]}
		body := strings.Fields(speedText(r, 30, false))
		for k := range 2 + f%2 {
			summary := slices.Clone(subject)
			summary[k%3] += []string{"", "s", "ing"}[k]
			own := slices.Clone(body)
			for j := range own {
				if r.IntN(3) == 0 {
					own[j] = speedWord(r, true)
				}
			}
			add(kind, sc, version{strings.Join(summary, " "), strings.Join(own, " "), at(1000 + f*3 + k)})
		}
	}
	for range 20 {
		v := version{speedText(r, 4, false), speedText(r, 25, false), at(2000)}
		sc, kind := scope(), kinds[r.IntN(len(kinds))]
		add(kind, sc, v)
		add(kind, sc, v)
	}
	var set evaluation.Set
	data, err := json.Marshal(map[string]any{"records": records})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &set); err != nil {
		t.Fatal(err)
	}
	return &set
}

// speedPrompts are the generated prompts: from a few bytes up to 2,400,
// with prompts over 2,048 bytes cut inside a character, two-word prompts
// on a generic word, prompts that match only through an inflection, and
// lowercase either-or questions.
func speedPrompts() []string {
	r := rand.New(rand.NewPCG(476, 12))
	var out []string
	for i := range 240 {
		size := []int{8 + r.IntN(60), 60 + r.IntN(200), 260 + r.IntN(800), 1060 + r.IntN(1340)}[i%4]
		var b strings.Builder
		for b.Len() < size {
			b.WriteString(speedText(r, 3+r.IntN(10), true))
			b.WriteString([]string{"? ", ". ", "\n", "! "}[r.IntN(4)])
		}
		p := b.String()
		for len(p) > size && size < len(p) {
			p = p[:size]
		}
		out = append(out, strings.ToValidUTF8(p, ""))
	}
	for range 20 {
		// 2,047 bytes, then a two-byte character across the 2,048 limit.
		p := speedText(r, 400, true)
		for len(p) < 2047 {
			p += " " + speedText(r, 20, true)
		}
		out = append(out, p[:2047]+"é "+speedText(r, 30, true))
	}
	for range 20 {
		out = append(out, speedGeneric[r.IntN(len(speedGeneric))]+" "+speedStems[r.IntN(len(speedStems))]+"zz")
	}
	for range 20 {
		out = append(out, "What about the "+speedStems[r.IntN(len(speedStems))]+[]string{"s", "ing", "ed"}[r.IntN(3)]+"?")
	}
	for range 10 {
		out = append(out, "should i use "+strings.ToLower(speedNames[r.IntN(len(speedNames))])+" or "+speedStems[r.IntN(len(speedStems))]+"?")
	}
	return out
}

// short is a fingerprint of text.
func short(text string) string {
	s := sha256.Sum256([]byte(text))
	return hex.EncodeToString(s[:8])
}

// packetDump is every part of a packet the ranking decides, floats at full
// precision.
func packetDump(p memory.Packet) string {
	var b strings.Builder
	for _, r := range p.Current {
		b.WriteString(r.ID + " ")
	}
	b.WriteString("\n")
	for _, c := range p.Conflicts {
		fmt.Fprintf(&b, "conflict %s", c.RecordID)
		for _, r := range c.Revisions {
			b.WriteString(" " + r.ID)
		}
		fmt.Fprintf(&b, " %v\n", c.MoveScopes)
	}
	ids := map[string]bool{}
	for _, m := range []map[string]float64{p.Strength, p.Evidence, p.Anchor} {
		for id := range m {
			ids[id] = true
		}
	}
	for _, m := range []map[string]bool{p.Incidental, p.Titled} {
		for id := range m {
			ids[id] = true
		}
	}
	g := func(x float64) string { return strconv.FormatFloat(x, 'g', -1, 64) }
	for _, id := range slices.Sorted(func(yield func(string) bool) {
		for id := range ids {
			if !yield(id) {
				return
			}
		}
	}) {
		fmt.Fprintf(&b, "%s %s %s %s %v %v\n", id, g(p.Strength[id]), g(p.Evidence[id]), g(p.Anchor[id]), p.Incidental[id], p.Titled[id])
	}
	for _, id := range slices.Sorted(func(yield func(string) bool) {
		for id := range p.Newer {
			if !yield(id) {
				return
			}
		}
	}) {
		fmt.Fprintf(&b, "newer %s %s\n", id, p.Newer[id].ID)
	}
	fmt.Fprintf(&b, "unfound %s absent %q\n", g(p.Unfound), p.AbsentNames)
	return b.String()
}

// speedCoverage counts the cases #476's change touches that the answers
// reached.
type speedCoverage struct {
	ties, newerPlaced, midRune, inflectionOnly, genericLone int
}

// speedAnswers answers every generated prompt every way the ranking
// serves: memory_context's text with no ranking, with goldenRanking's and
// through the meaning gate with goldenGateMatrix's stand-in scores; every
// packet recallPrompt builds; search's every-scope recall; and, for every
// eighth prompt, memory_compile's text. One line per answer.
func speedAnswers(t *testing.T) ([]string, speedCoverage) {
	t.Helper()
	m, err := evaluation.Build(speedSet(t), t.TempDir()+"/signet.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	m.CacheReads()
	ranking := goldenRanking(m)
	var out []string
	var cov speedCoverage
	line := func(i int, what, text string) { out = append(out, fmt.Sprintf("%d %s %s", i, what, short(text))) }
	for i, prompt := range speedPrompts() {
		if len(prompt) > contextMaxPromptBytes && !utf8.RuneStart(prompt[contextMaxPromptBytes]) {
			cov.midRune++
		}
		in := ContextInput{Event: "prompt", Prompt: prompt}
		none, err := memoryContextRanked(m, in, nil, nil)
		if err != nil {
			t.Fatalf("prompt %d: %v", i, err)
		}
		line(i, "text", none.text)
		ranked, err := memoryContextRanked(m, in, nil, ranking)
		if err != nil {
			t.Fatalf("prompt %d: %v", i, err)
		}
		line(i, "ranked", ranked.text)
		matrix, query := goldenGateMatrix(t, m, prompt)
		gated, err := memoryContextGated(m, ContextInput{Event: "prompt", Prompt: prompt, meaning: &meaningPrompt{query: query, matrix: matrix}}, nil, nil, defaultGate)
		if err != nil {
			t.Fatalf("prompt %d: %v", i, err)
		}
		line(i, "gate", gated.text)
		packets, withLeads, _, err := recallPrompt(m, prompt)
		if err != nil {
			t.Fatalf("prompt %d: %v", i, err)
		}
		// recallPrompt's queries, in its order: the prompt's, then each
		// question clause's that has a significant term.
		var queries []string
		for _, q := range append([]string{prompt}, questionClauses(prompt)...) {
			if s := significant(q); s != "" {
				queries = append(queries, s)
			}
		}
		for j, p := range append(packets, withLeads...) {
			line(i, fmt.Sprintf("packet-%d", j), packetDump(p))
			speedCount(&cov, p)
			speedQueryCount(&cov, queries[j%len(queries)], p)
		}
		if every, err := m.RecallScopeEvery(prompt); err != nil {
			line(i, "every", "refused: "+err.Error())
		} else {
			line(i, "every", packetDump(every))
			speedCount(&cov, every)
		}
		if i%8 == 0 && len(prompt) <= contextMaxPromptBytes {
			c, err := m.Compile(memory.CompileInput{Query: prompt}, func(r memory.CompileResult) int { return len(r.Text) })
			if err != nil {
				line(i, "compile", "refused: "+err.Error())
			} else {
				line(i, "compile", c.Text)
			}
		}
	}
	return out, cov
}

// speedCount adds a packet's cases to cov: adjacent matches with the same
// score (ordered by revision ID), newer records placed just ahead of the
// older on their subject, matches whose text holds none of the query's
// terms (only an inflection matched), and lone incidental matches on a
// two-term query with a generic word.
func speedCount(cov *speedCoverage, p memory.Packet) {
	for j := 1; j < len(p.Current); j++ {
		a, b := p.Current[j-1].ID, p.Current[j].ID
		if p.Strength[a] == p.Strength[b] && p.Evidence[a] == p.Evidence[b] && p.Strength[a] > 0 {
			cov.ties++
		}
		if n, ok := p.Newer[b]; ok && n.ID == a {
			cov.newerPlaced++
		}
	}
}

// speedQueryCount adds the cases that need the query: matches made only
// through an inflection (no query term among the record's words, one an
// inflection of one of them), and lone incidental matches on a two-term
// query with a generic word.
func speedQueryCount(cov *speedCoverage, query string, p memory.Packet) {
	terms := speedTerms(query)
	generic := slices.ContainsFunc(terms, memory.IsGenericWord)
	for _, r := range p.Current {
		words := speedTerms(r.Summary + " " + r.Body)
		if !slices.ContainsFunc(terms, func(t string) bool { return slices.Contains(words, t) }) &&
			slices.ContainsFunc(terms, func(t string) bool {
				return slices.ContainsFunc(words, func(w string) bool { return speedInflected(t, w) || speedInflected(w, t) })
			}) {
			cov.inflectionOnly++
		}
		if len(terms) == 2 && generic && p.Incidental[r.ID] {
			cov.genericLone++
		}
	}
}

// speedTerms and speedInflected are memory's tokenizer and inflection
// fallback as of ba2254d9, kept here so the count needs no unexported code.
var speedWordPattern = regexp.MustCompile(`[\pL\pN][\pL\pN._-]*`)

func speedTerms(text string) []string {
	out := speedWordPattern.FindAllString(strings.ToLower(text), -1)
	for i := range out {
		out[i] = strings.TrimRight(out[i], ".")
	}
	return out
}

func speedInflected(base, word string) bool {
	if len(base) < 4 {
		return false
	}
	for _, r := range base + word {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	for _, suffix := range []string{"s", "es", "ed", "ing"} {
		if word == base+suffix {
			return true
		}
	}
	return strings.HasSuffix(base, "e") && (word == base+"d" || word == strings.TrimSuffix(base, "e")+"ing")
}

// TestRecordSpeedGolden writes goldenSpeed from the code it runs in:
// bin/context-golden-476 runs it at ba2254d9.
func TestRecordSpeedGolden(t *testing.T) {
	if os.Getenv("MANDALORE_RECORD_SPEED_GOLDEN") == "" {
		t.Skip("bin/context-golden-476 sets MANDALORE_RECORD_SPEED_GOLDEN")
	}
	lines, _ := speedAnswers(t)
	if err := os.WriteFile(goldenSpeed, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The generated corpus's answers are ba2254d9's, every way the ranking
// serves, and the corpus reaches every case #476's change touches
// (#476 acceptance 1, plan review M2).
func TestSpeedCorpusUnchangedFromBa2254d9(t *testing.T) {
	plainBuildOnly(t)
	want, err := os.ReadFile(goldenSpeed)
	if err != nil {
		t.Fatal(err)
	}
	got, cov := speedAnswers(t)
	wantLines := strings.Split(strings.TrimSuffix(string(want), "\n"), "\n")
	if len(got) != len(wantLines) {
		t.Fatalf("%d answers, ba2254d9 gave %d", len(got), len(wantLines))
	}
	differ := 0
	for i := range got {
		if got[i] != wantLines[i] {
			if differ < 10 {
				t.Errorf("answer %q, ba2254d9 gave %q", got[i], wantLines[i])
			}
			differ++
		}
	}
	if differ > 0 {
		t.Fatalf("%d of %d answers differ from ba2254d9's", differ, len(got))
	}
	t.Logf("%d answers match ba2254d9's; coverage %+v", len(got), cov)
	if cov.ties == 0 || cov.newerPlaced == 0 || cov.midRune == 0 || cov.inflectionOnly == 0 || cov.genericLone == 0 {
		t.Fatalf("the corpus misses a case the change touches: %+v", cov)
	}
}
