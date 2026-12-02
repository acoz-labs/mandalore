// Package sanitize cuts agent-written HTML to the allowlist a puck's html
// block may hold (docs/design/3.0/07-pucks-and-holotable.md, "What HTML a
// puck may contain"; the contract is in docs/changes/312-pucks-holotable
// /plan.md, "The sanitizer's contract").
//
// It parses with the HTML5 algorithm browsers use, as a fragment in a div
// (where the page puts a block), walks the tree against a positive
// allowlist, rebuilds every kept attribute from its checked value, and
// serializes from the tree. Anything not listed is removed. The result is a
// fixed point: sanitizing it again changes nothing, and it parses to the
// same tree in a div and in a template, the two places the page puts it.
package sanitize

import (
	"bytes"
	"errors"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Limits on a block's HTML.
const (
	MaxBytes = 256 << 10 // before and after sanitizing
	MaxDepth = 512       // elements nested in the parsed input
)

var (
	// ErrTooLarge is a block over MaxBytes; the tool answers limit.exceeded.
	ErrTooLarge = errors.New("html is over 256 KiB")
	// ErrTooDeep is a block nested deeper than MaxDepth; limit.exceeded.
	ErrTooDeep = errors.New("html is nested deeper than 512 elements")
	// ErrInvalidUTF8 is input that isn't UTF-8; input.invalid.
	ErrInvalidUTF8 = errors.New("html is not valid UTF-8")
	// ErrUnstable is input whose sanitized form doesn't settle; input.invalid.
	// No known input reaches it; it keeps the fixed point a guarantee.
	ErrUnstable = errors.New("html doesn't settle to a stable form")
)

// Classes are the class names Mandalore's page stylesheet defines; any
// other class is removed. The stylesheet must define exactly these.
var Classes = []string{"note", "warning", "muted", "lead", "center", "nowrap", "columns-2", "columns-3"}

// Removal is one kind of thing the sanitizer removed and how many times:
// an element ("script"), an attribute ("attribute onclick"), a comment,
// or text that can't stand where it was. It never holds content.
type Removal struct {
	What  string `json:"what"`
	Count int    `json:"count"`
}

// Result is the sanitized HTML and what was removed, for the receipt.
type Result struct {
	HTML    string    `json:"html"`
	Removed []Removal `json:"removed,omitempty"`
}

// Sanitize cuts in to the allowlist. It refuses input over MaxBytes, input
// nested deeper than MaxDepth, invalid UTF-8, and output over MaxBytes.
func Sanitize(in string) (Result, error) {
	if len(in) > MaxBytes {
		return Result{}, ErrTooLarge
	}
	if !utf8.ValidString(in) {
		return Result{}, ErrInvalidUTF8
	}
	report := map[string]int{}
	out, err := pass(in, report)
	if err != nil {
		return Result{}, err
	}
	// Removing an element can leave a shape the parser would build
	// differently (a p lifted into a p); another pass settles it. Stop at
	// a fixed point, or refuse.
	for range 3 {
		next, err := pass(out, report)
		if err != nil {
			return Result{}, err
		}
		if next == out {
			if !stableInTemplate(out) {
				return Result{}, ErrUnstable
			}
			if len(out) > MaxBytes {
				return Result{}, ErrTooLarge
			}
			return Result{HTML: out, Removed: summarize(report)}, nil
		}
		out = next
	}
	return Result{}, ErrUnstable
}

// pass parses s in a div, walks it against the allowlist and serializes.
func pass(s string, report map[string]int) (string, error) {
	nodes, err := parse(s, divContext())
	if err != nil {
		return "", err
	}
	root := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	for _, n := range nodes {
		if depth(n, 0) > MaxDepth {
			return "", ErrTooDeep
		}
		w := walker{report: report}
		w.copy(n, root, false)
	}
	var b bytes.Buffer
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		if err := html.Render(&b, c); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

func parse(s string, context *html.Node) ([]*html.Node, error) {
	nodes, err := html.ParseFragment(strings.NewReader(s), context)
	if err != nil && strings.Contains(err.Error(), "open stack of elements exceeds") {
		// The parser's own depth limit, also 512.
		return nil, ErrTooDeep
	}
	return nodes, err
}

func divContext() *html.Node {
	return &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
}

func templateContext() *html.Node {
	return &html.Node{Type: html.ElementNode, Data: "template", DataAtom: atom.Template}
}

// stableInTemplate reports whether s parses in a template to the tree it
// parses to in a div: the page's live update puts it in a template.
func stableInTemplate(s string) bool {
	a, err1 := render(s, divContext())
	b, err2 := render(s, templateContext())
	return err1 == nil && err2 == nil && a == s && b == s
}

func render(s string, context *html.Node) (string, error) {
	nodes, err := parse(s, context)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	for _, n := range nodes {
		if err := html.Render(&b, n); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

func depth(n *html.Node, d int) int {
	if n.Type == html.ElementNode {
		d++
	}
	most := d
	if d > MaxDepth {
		return d
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if cd := depth(c, d); cd > most {
			most = cd
			if most > MaxDepth {
				return most
			}
		}
	}
	return most
}

// allowed lists each element the sanitizer keeps and the attributes it may
// keep, beside class, which every allowed element may carry.
var allowed = map[atom.Atom][]string{
	atom.H1: nil, atom.H2: nil, atom.H3: nil, atom.H4: nil, atom.H5: nil, atom.H6: nil,
	atom.P: nil, atom.Blockquote: nil, atom.Pre: nil, atom.Code: nil, atom.Hr: nil, atom.Br: nil,
	atom.Ul: nil, atom.Ol: {"start"}, atom.Li: nil, atom.Dl: nil, atom.Dt: nil, atom.Dd: nil,
	atom.Table: nil, atom.Caption: nil, atom.Thead: nil, atom.Tbody: nil, atom.Tfoot: nil, atom.Tr: nil,
	atom.Th: {"colspan", "rowspan", "scope"}, atom.Td: {"colspan", "rowspan"},
	atom.Details: {"open"}, atom.Summary: nil, atom.Figure: nil, atom.Figcaption: nil,
	atom.Em: nil, atom.Strong: nil, atom.B: nil, atom.I: nil, atom.U: nil, atom.S: nil, atom.Del: nil,
	atom.Ins: nil, atom.Mark: nil, atom.Small: nil, atom.Sub: nil, atom.Sup: nil, atom.Kbd: nil,
	atom.Samp: nil, atom.Var: nil, atom.Q: nil, atom.Span: nil,
	atom.Abbr: {"title"}, atom.Cite: {"data-chaincode"}, atom.A: {"href", "title"},
	atom.Img: {"src", "alt", "width", "height"},
}

// dropWithContent are removed with everything inside them: their content
// is raw text, script, another namespace, or a document of its own.
var dropWithContent = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Template: true, atom.Svg: true, atom.Math: true,
	atom.Iframe: true, atom.Frame: true, atom.Frameset: true, atom.Object: true, atom.Embed: true,
	atom.Applet: true, atom.Noscript: true, atom.Noembed: true, atom.Noframes: true, atom.Xmp: true,
	atom.Plaintext: true, atom.Title: true, atom.Textarea: true, atom.Select: true, atom.Option: true,
	atom.Head: true,
}

// dropWithContentByName covers elements without an atom.
var dropWithContentByName = map[string]bool{"portal": true}

// tableParts must stand in a table's structure; anywhere else they are
// removed and their content lifted.
var tableParent = map[atom.Atom][]atom.Atom{
	atom.Caption: {atom.Table},
	atom.Thead:   {atom.Table},
	atom.Tbody:   {atom.Table},
	atom.Tfoot:   {atom.Table},
	atom.Tr:      {atom.Table, atom.Thead, atom.Tbody, atom.Tfoot},
	atom.Th:      {atom.Tr},
	atom.Td:      {atom.Tr},
}

// tableStructure holds only table parts (and whitespace) as children.
var tableStructure = map[atom.Atom]bool{atom.Table: true, atom.Thead: true, atom.Tbody: true, atom.Tfoot: true, atom.Tr: true}

type walker struct {
	report map[string]int
}

func (w walker) note(what string) { w.report[what]++ }

// copy copies n, as far as the allowlist keeps it, under parent. inLink is
// whether n sits inside a kept a.
func (w walker) copy(n, parent *html.Node, inLink bool) {
	switch n.Type {
	case html.TextNode:
		text := strings.ReplaceAll(n.Data, "\x00", "�")
		if inLink {
			text = stripInvisible(text)
		}
		if tableStructure[parent.DataAtom] && parent.Namespace == "" {
			if strings.Trim(text, " \t\n\f\r") != "" {
				w.note("text in a table's structure")
			}
			return
		}
		if text != "" {
			parent.AppendChild(&html.Node{Type: html.TextNode, Data: text})
		}
		return
	case html.CommentNode:
		w.note("comment")
		return
	case html.DoctypeNode:
		w.note("doctype")
		return
	case html.ElementNode:
	default:
		return
	}
	name := elementName(n)
	if n.Namespace != "" || dropWithContent[n.DataAtom] || dropWithContentByName[n.Data] {
		w.note(name)
		return
	}
	attrs, keep := allowed[n.DataAtom]
	if keep && n.DataAtom == 0 {
		keep = false
	}
	if keep {
		if parents, ok := tableParent[n.DataAtom]; ok && !isOneOf(parent, parents) {
			keep = false
		}
	}
	if keep && tableStructure[parent.DataAtom] && tableParent[n.DataAtom] == nil {
		// Only table parts stand in a table's structure.
		w.note(name)
		return
	}
	if !keep {
		w.note(name)
		if n.FirstChild == nil {
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			w.copy(c, parent, inLink)
		}
		return
	}
	out := &html.Node{Type: html.ElementNode, Data: n.Data, DataAtom: n.DataAtom}
	out.Attr = w.attributes(n, attrs)
	if n.DataAtom == atom.Img && attr(out, "src") == "" {
		w.note("img without a blob source")
		return
	}
	if n.DataAtom == atom.A && attr(out, "href") != "" {
		out.Attr = append(out.Attr, html.Attribute{Key: "rel", Val: "noopener noreferrer"})
	}
	parent.AppendChild(out)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		w.copy(c, out, inLink || n.DataAtom == atom.A)
	}
}

func isOneOf(n *html.Node, atoms []atom.Atom) bool {
	if n.Namespace != "" {
		return false
	}
	for _, a := range atoms {
		if n.DataAtom == a {
			return true
		}
	}
	return false
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// attributes keeps n's attributes that the allowlist names for it, each
// rebuilt from its checked value, in a fixed order.
func (w walker) attributes(n *html.Node, names []string) []html.Attribute {
	var out []html.Attribute
	seen := map[string]bool{}
	for _, a := range n.Attr {
		key := a.Key
		if a.Namespace != "" || strings.Contains(key, ":") {
			w.note("namespaced attribute")
			continue
		}
		if seen[key] {
			continue // the parser keeps the first of a repeated attribute
		}
		if key == "rel" && n.DataAtom == atom.A {
			continue // replaced by the server's own rel, not a removal
		}
		seen[key] = true
		val := strings.ReplaceAll(a.Val, "\x00", "�")
		var kept string
		ok := false
		switch {
		case key == "class":
			kept, ok = classes(val)
		case !contains(names, key):
		case key == "href":
			kept, ok = href(val)
		case key == "src":
			kept, ok = val, blobPath.MatchString(val)
		case key == "start":
			kept, ok = val, val != "" && digits(val, 6)
		case key == "colspan" || key == "rowspan":
			kept, ok = val, inRange(val, 3, 1, 100)
		case key == "width" || key == "height":
			kept, ok = val, inRange(val, 4, 1, 4096)
		case key == "scope":
			kept, ok = val, val == "row" || val == "col" || val == "rowgroup" || val == "colgroup"
		case key == "open":
			kept, ok = "", val == ""
		case key == "data-chaincode":
			kept, ok = val, chaincodeID.MatchString(val)
		case key == "title" || key == "alt":
			kept, ok = val, true
		}
		if !ok {
			w.note("attribute " + reportName(key))
			continue
		}
		if key == "class" && kept != val {
			w.note("class name")
		}
		out = append(out, html.Attribute{Key: key, Val: kept})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func digits(s string, most int) bool {
	if len(s) > most {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func inRange(s string, most, lo, hi int) bool {
	if s == "" || !digits(s, most) {
		return false
	}
	v, err := strconv.Atoi(s)
	return err == nil && v >= lo && v <= hi
}

// classes keeps the listed class names, in order, once each.
func classes(v string) (string, bool) {
	var kept []string
	for _, c := range strings.FieldsFunc(v, isASCIISpace) {
		if contains(Classes, c) && !contains(kept, c) {
			kept = append(kept, c)
		}
	}
	return strings.Join(kept, " "), len(kept) > 0
}

func isASCIISpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\f' || r == '\r'
}

// idAlphabet is a new typed ID's body: 26 digits of lowercase Crockford
// base32 (internal/signetdb/ids.go).
const idAlphabet = `[0-9a-hjkmnp-tv-z]{26}`

var (
	blobPath    = regexp.MustCompile(`^/b/[0-9a-f]{64}$`)
	puckPath    = regexp.MustCompile(`^/p/puck-` + idAlphabet + `$`)
	chaincodeID = regexp.MustCompile(`^chc-` + idAlphabet + `$`)
	// absolute is the shape an absolute link must have before Go parses
	// it, so Go's parser and a browser's can't read it differently:
	// printable ASCII, the scheme followed by exactly "//", no backslash.
	absolute = regexp.MustCompile(`^(?i:https?)://[!-~]+$`)
	hostName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*\.?$`)
)

// href keeps a link to an http or https URL, to a puck page, or to the
// Creed, rebuilt from its parsed parts.
func href(v string) (string, bool) {
	v = strings.Trim(v, " \t\n\f\r")
	if v == "/creed" || puckPath.MatchString(v) {
		return v, true
	}
	if !absolute.MatchString(v) || strings.ContainsRune(v, '\\') {
		return "", false
	}
	u, err := url.Parse(v)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		if !strings.Contains(host, ":") || strings.ContainsAny(host, "%") {
			return "", false
		}
	} else if !hostName.MatchString(host) {
		return "", false
	}
	if p := u.Port(); p != "" && (len(p) > 5 || !digits(p, 5)) {
		return "", false
	}
	if u.Port() == "" && strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	rebuilt := url.URL{Scheme: scheme, Host: strings.ToLower(u.Host), Path: u.Path, RawPath: u.RawPath,
		RawQuery: u.RawQuery, Fragment: u.Fragment, RawFragment: u.RawFragment, ForceQuery: u.ForceQuery}
	out := rebuilt.String()
	if !absolute.MatchString(out) || strings.ContainsRune(out, '\\') {
		return "", false
	}
	return out, true
}

// stripInvisible removes bidi override and isolate controls and zero-width
// characters from link text, so it can't disguise where a link goes.
func stripInvisible(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069,
			r >= 0x200B && r <= 0x200D, r == 0x2060, r == 0xFEFF:
			return -1
		}
		return r
	}, s)
}

// elementName is what the report says of a removed element: its name when
// HTML, SVG or MathML defines it, else "other element", so the report
// never repeats a name the input made up.
func elementName(n *html.Node) string {
	name := "other element"
	if atom.Lookup([]byte(n.Data)) != 0 {
		name = n.Data
	}
	if n.Namespace != "" {
		return n.Namespace + " " + name
	}
	return name
}

// reportName is what the report says of a removed attribute: its name when
// it is a known one, else "other".
func reportName(s string) string {
	if atom.Lookup([]byte(s)) != 0 {
		return s
	}
	return "other"
}

// summarize sorts the report and caps it at 32 kinds, folding the rest
// into "other".
func summarize(report map[string]int) []Removal {
	var out []Removal
	for k, v := range report {
		out = append(out, Removal{What: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].What < out[j].What })
	if len(out) > 32 {
		rest := 0
		for _, r := range out[31:] {
			rest += r.Count
		}
		out = append(out[:31], Removal{What: "other", Count: rest})
	}
	return out
}
