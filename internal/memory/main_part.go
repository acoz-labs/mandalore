package memory

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A dotted name's main part (#473, docs/retrieval.md "Dotted names"): the
// word a record is likely to use for examplename.net or examplefile.go. It
// is worked out from a query only, never from a record, and only record
// search and memory_compile use it.

// Domain endings. After one of the bare ones, a longer name than
// name.ending or www.name.ending may be a shared host's (pages, workers),
// whose user's name can't be told from the host's, so it has no main part.
var (
	domainEndings     = wordSet("com net org")
	bareDomainEndings = wordSet("dev ai app co")
	// countryEndings count only after one of secondLevels (co.uk).
	countryEndings = wordSet("uk au nz jp")
	secondLevels   = wordSet("co com org net ac gov edu")
	fileEndings    = wordSet("go md json py rb rs sh ts")
)

func wordSet(words string) map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.Fields(words) {
		set[w] = true
	}
	return set
}

// mainPart is a query term's main part, or "" when it has none: a domain's
// is the label before its ending, a file name's its first label. A term
// with a label that holds no letter (4.0.1, 10.0.0.1, release-4.0.1.md)
// stays whole, as does one whose main part is an ending itself, a function
// word or shorter than three characters.
func mainPart(term string) string {
	labels := strings.Split(term, ".")
	n := len(labels)
	if n < 2 || slices.ContainsFunc(labels, func(l string) bool { return !strings.ContainsFunc(l, unicode.IsLetter) }) {
		return ""
	}
	main, last := "", labels[n-1]
	switch {
	case fileEndings[last]:
		main = labels[0]
	case domainEndings[last]:
		main = labels[n-2]
	case bareDomainEndings[last] && (n == 2 || n == 3 && labels[0] == "www"):
		main = labels[n-2]
	case countryEndings[last] && n > 2 && secondLevels[labels[n-2]]:
		main = labels[n-3]
	}
	if utf8.RuneCountInString(main) < 3 || functionWords[main] ||
		domainEndings[main] || bareDomainEndings[main] || countryEndings[main] || fileEndings[main] {
		return ""
	}
	return main
}

// mainPartQuery is a query with its dotted names replaced by their main
// parts.
type mainPartQuery struct {
	text string
	// names are the query's dotted names that have a main part, each once.
	names []string
	// parts are the main parts the query doesn't also type as words of
	// their own. They match a record's text, never its identifiers.
	parts map[string]bool
}

// withMainParts is query with main parts, and false when no term has one.
func withMainParts(query string) (mainPartQuery, bool) {
	out := mainPartQuery{parts: map[string]bool{}}
	words := terms(query)
	typed := map[string]bool{}
	for i, w := range words {
		main := mainPart(w)
		if main == "" {
			typed[w] = true
			continue
		}
		if !slices.Contains(out.names, w) {
			out.names = append(out.names, w)
		}
		words[i] = main
		out.parts[main] = true
	}
	for w := range typed {
		delete(out.parts, w)
	}
	out.text = strings.Join(words, " ")
	return out, len(out.names) > 0
}

// JoinAfter joins two rankings of one query (#473): typed up to and
// including last, then main, then what is left of typed, each ID once. With
// last empty, or not in typed, main comes first. Everything up to last
// keeps the place typed gives it.
func JoinAfter(typed, main []string, last string) []string {
	out := make([]string, 0, len(typed)+len(main))
	seen := map[string]bool{}
	add := func(ids []string) {
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	if last != "" {
		for i, id := range typed {
			if id == last {
				add(typed[:i+1])
				break
			}
		}
	}
	add(main)
	add(typed)
	return out
}
