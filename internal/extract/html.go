package extract

import (
	"bytes"
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/net/html/charset"
)

// The HTML extractor keeps a page's main content: it drops boilerplate by
// element (navigation, footers, asides, forms, scripts) and by class, id or
// role names that mark it, then takes the page's <article>, else its <main>
// or role=main, else its <body>. It errs towards keeping text: a citation
// can only quote what was kept (note 12's build decisions record the
// candidate test behind this choice).

// boilerplate matches class, id and role words that mark boilerplate.
var boilerplate = regexp.MustCompile(`(?i)(^|[-_ ])(nav|navbar|menu|sidebar|side|footer|foot|bottom|header|topbar|masthead|breadcrumbs?|comments?|commentlist|share|social|related|promo|ads?|advert|advertisement|cookie|banner|newsletter|subscribe|login|pager|pagination|prevnext|rating|tags|similar|most-read|breaking|jump|sig|signature|search)([-_ ]|$)`)

// dropped are elements removed with their content.
var dropped = map[atom.Atom]bool{atom.Nav: true, atom.Footer: true, atom.Aside: true, atom.Form: true, atom.Script: true,
	atom.Style: true, atom.Noscript: true, atom.Button: true, atom.Template: true, atom.Iframe: true, atom.Object: true,
	atom.Embed: true, atom.Svg: true, atom.Math: true, atom.Select: true, atom.Textarea: true, atom.Input: true, atom.Head: true}

// blocks end a line before and after them.
var blocks = map[atom.Atom]bool{atom.P: true, atom.Div: true, atom.Li: true, atom.Tr: true, atom.Pre: true, atom.Blockquote: true,
	atom.Figcaption: true, atom.Dt: true, atom.Dd: true, atom.Br: true, atom.Table: true, atom.Ul: true, atom.Ol: true,
	atom.Dl: true, atom.Section: true, atom.Article: true, atom.Main: true, atom.Header: true, atom.Figure: true,
	atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true, atom.Hr: true,
	atom.Body: true, atom.Address: true, atom.Details: true, atom.Summary: true, atom.Caption: true}

func htmlText(data []byte, mediaType string) (Text, error) {
	r, err := charset.NewReader(bytes.NewReader(data), mediaType)
	if err != nil {
		return Text{}, err
	}
	doc, err := html.Parse(r)
	if err != nil {
		return Text{}, err
	}
	var w builder
	writeHTML(&w, mainContent(doc))
	return w.result(), nil
}

// mainContent drops boilerplate from doc and returns the node holding the
// page's main content.
func mainContent(doc *html.Node) *html.Node {
	dropBoilerplate(doc)
	if n := find(doc, func(n *html.Node) bool { return n.DataAtom == atom.Article }); n != nil {
		return n
	}
	if n := find(doc, func(n *html.Node) bool { return n.DataAtom == atom.Main || attr(n, "role") == "main" }); n != nil {
		return n
	}
	if n := find(doc, func(n *html.Node) bool { return n.DataAtom == atom.Body }); n != nil {
		return n
	}
	return doc
}

// dropBoilerplate removes boilerplate elements. A <header> holding the
// page's <h1> stays: some pages put their title there. It walks with an
// explicit stack, so a deep tree can't exhaust the goroutine's stack.
func dropBoilerplate(root *html.Node) {
	stack := []*html.Node{root}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for c := n.FirstChild; c != nil; {
			next := c.NextSibling
			if c.Type == html.ElementNode && isBoilerplate(c) {
				n.RemoveChild(c)
			} else {
				stack = append(stack, c)
			}
			c = next
		}
	}
}

func isBoilerplate(n *html.Node) bool {
	if dropped[n.DataAtom] {
		return true
	}
	if n.DataAtom == atom.Header && find(n, func(n *html.Node) bool { return n.DataAtom == atom.H1 }) == nil {
		return true
	}
	for _, a := range n.Attr {
		if (a.Key == "class" || a.Key == "id" || a.Key == "role") && !strings.Contains(strings.ToLower(a.Val), "main") && boilerplate.MatchString(a.Val) {
			return true
		}
	}
	return false
}

// find returns the first node, in document order, that ok accepts.
func find(root *html.Node, ok func(*html.Node) bool) *html.Node {
	stack := []*html.Node{root}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if ok(n) {
			return n
		}
		for c := n.LastChild; c != nil; c = c.PrevSibling {
			stack = append(stack, c)
		}
	}
	return nil
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// writeHTML writes a node's text: one line per block, headings as heading
// lines, list items with "- ", table cells separated by a space, and <pre>
// keeping its line breaks. It walks with an explicit stack.
func writeHTML(w *builder, root *html.Node) {
	var cur strings.Builder
	headingLevel := 0
	flush := func() {
		if headingLevel > 0 {
			w.heading(headingLevel, cur.String())
		} else {
			w.line(cur.String())
		}
		cur.Reset()
	}
	type frame struct {
		n      *html.Node
		closer bool
		pre    bool
	}
	stack := []frame{{n: root}}
	for len(stack) > 0 && !w.full {
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		n := f.n
		if f.closer {
			flush()
			if level := headingOf(n); level > 0 {
				headingLevel = 0
			}
			continue
		}
		switch n.Type {
		case html.TextNode:
			if f.pre {
				lines := strings.Split(n.Data, "\n")
				for i, part := range lines {
					if i > 0 {
						flush()
					}
					cur.WriteString(part)
				}
			} else {
				cur.WriteString(n.Data)
			}
			continue
		case html.ElementNode:
			if dropped[n.DataAtom] {
				continue
			}
		case html.DocumentNode:
		default:
			continue
		}
		block := n.Type == html.ElementNode && blocks[n.DataAtom]
		if block {
			flush()
			stack = append(stack, frame{n: n, closer: true})
		}
		if n.Type == html.ElementNode {
			if level := headingOf(n); level > 0 && headingLevel == 0 {
				headingLevel = level
			}
			switch n.DataAtom {
			case atom.Li:
				cur.WriteString("- ")
			case atom.Td, atom.Th:
				cur.WriteString(" ")
			}
		}
		pre := f.pre || n.DataAtom == atom.Pre
		for c := n.LastChild; c != nil; c = c.PrevSibling {
			stack = append(stack, frame{n: c, pre: pre})
		}
	}
	flush()
}

func headingOf(n *html.Node) int {
	switch n.DataAtom {
	case atom.H1:
		return 1
	case atom.H2:
		return 2
	case atom.H3:
		return 3
	case atom.H4:
		return 4
	case atom.H5:
		return 5
	case atom.H6:
		return 6
	}
	return 0
}
