package board

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// connector reads a scene given as element JSON.
func connector(t *testing.T, els ...string) *Connector {
	t.Helper()
	byID := map[string]json.RawMessage{}
	for _, e := range els {
		var head struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(e), &head); err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		byID[head.ID] = json.RawMessage(e)
	}
	return NewConnector(func(id string) (json.RawMessage, bool) { r, ok := byID[id]; return r, ok })
}

func shapeJSON(id string, entries ...string) string {
	var list []string
	for _, e := range entries {
		kind := map[byte]string{'a': "arrow", 't': "text"}[e[0]]
		list = append(list, fmt.Sprintf(`{"id":%q,"type":%q}`, e[2:], kind))
	}
	return fmt.Sprintf(`{"id":%q,"type":"rectangle","x":0,"y":0,"boundElements":[%s]}`, id, strings.Join(list, ","))
}

func labelJSON(id, container, text string) string {
	return fmt.Sprintf(`{"id":%q,"type":"text","x":0,"y":0,"containerId":%q,"text":%q,"originalText":%q}`, id, container, text, text)
}

func arrowJSON(id, from, to string, entries ...string) string {
	b := func(x string) string {
		if x == "" {
			return "null"
		}
		return fmt.Sprintf(`{"elementId":%q,"focus":0,"gap":4}`, x)
	}
	var list []string
	for _, e := range entries {
		list = append(list, fmt.Sprintf(`{"id":%q,"type":"text"}`, e))
	}
	return fmt.Sprintf(`{"id":%q,"type":"arrow","x":0,"y":0,"startBinding":%s,"endBinding":%s,"boundElements":[%s]}`, id, b(from), b(to), strings.Join(list, ","))
}

func str(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func (c Connection) String() string {
	return fmt.Sprintf("%s: %s(%s) -> %s(%s) [%s]", c.Arrow, str(c.From), str(c.FromLabel), str(c.To), str(c.ToLabel), str(c.Caption))
}

// A board of the live board's shape (#425 acceptance 5, synthetic): nine
// labelled shapes, eight arrows bound at both ends, five of them
// captioned.
func TestConnectionsOfABoundBoard(t *testing.T) {
	var els []string
	arrowsOf := map[int][]string{}
	for i := range 8 {
		arrowsOf[i] = append(arrowsOf[i], "a:x"+fmt.Sprint(i))
		arrowsOf[i+1] = append(arrowsOf[i+1], "a:x"+fmt.Sprint(i))
	}
	for i := range 9 {
		els = append(els, shapeJSON(fmt.Sprintf("s%d", i), append([]string{fmt.Sprintf("t:l%d", i)}, arrowsOf[i]...)...),
			labelJSON(fmt.Sprintf("l%d", i), fmt.Sprintf("s%d", i), fmt.Sprintf("Step %d", i)))
	}
	for i := range 8 {
		var caption []string
		if i < 5 {
			caption = []string{fmt.Sprintf("c%d", i)}
			els = append(els, labelJSON(fmt.Sprintf("c%d", i), fmt.Sprintf("x%d", i), fmt.Sprintf("then %d", i)))
		}
		els = append(els, arrowJSON(fmt.Sprintf("x%d", i), fmt.Sprintf("s%d", i), fmt.Sprintf("s%d", i+1), caption...))
	}
	c := connector(t, els...)
	n, captions := 0, 0
	for i := range 8 {
		got, ok := c.Of(fmt.Sprintf("x%d", i))
		want := fmt.Sprintf("x%d: s%d(Step %d) -> s%d(Step %d) [", i, i, i, i+1, i+1)
		if !ok || !strings.HasPrefix(got.String(), want) {
			t.Fatalf("got %v, want %s…", got, want)
		}
		n++
		if got.Caption != nil {
			if *got.Caption != fmt.Sprintf("then %d", i) {
				t.Fatalf("caption %v", got)
			}
			captions++
		}
	}
	for _, id := range []string{"s0", "l0", "c0"} {
		if _, ok := c.Of(id); ok {
			t.Fatalf("%s isn't an arrow", id)
		}
	}
	if n != 8 || captions != 5 {
		t.Fatalf("%d connections, %d captions", n, captions)
	}
}

func TestConnectionEnds(t *testing.T) {
	long := strings.Repeat("é", 200) // 400 bytes
	c := connector(t,
		shapeJSON("a", "t:la"), labelJSON("la", "a", long),
		`{"id":"note","type":"text","x":0,"y":0,"text":"wrapped\nline","originalText":"wrapped line"}`,
		`{"id":"fr","type":"frame","x":0,"y":0,"name":"Roots"}`,
		`{"id":"img","type":"image","x":0,"y":0}`,
		`{"id":"ln","type":"line","x":0,"y":0}`,
		`{"id":"dead","type":"rectangle","x":0,"y":0,"isDeleted":true}`,
		shapeJSON("plain"),
		arrowJSON("half", "a", ""),
		arrowJSON("none", "", ""),
		arrowJSON("gone", "dead", "missing"),
		arrowJSON("free", "note", "fr"),
		arrowJSON("pic", "img", "plain"),
		arrowJSON("toLabel", "la", "ln"),
		arrowJSON("self", "self", "a"),
	)
	got := func(id string) string {
		conn, ok := c.Of(id)
		if !ok {
			return "absent"
		}
		return conn.String()
	}
	half, _ := c.Of("half")
	if half.FromLabel == nil || len(*half.FromLabel) > MaxLabelBytes || !utf8.ValidString(*half.FromLabel) || !strings.HasSuffix(*half.FromLabel, "…") {
		t.Fatalf("a long label: %q", str(half.FromLabel))
	}
	for id, want := range map[string]string{
		"half":    "half: a(" + *half.FromLabel + ") -> <nil>(<nil>) [<nil>]",
		"none":    "absent",
		"gone":    "absent",
		"free":    "free: note(wrapped line) -> fr(Roots) [<nil>]",
		"pic":     "pic: img(<nil>) -> plain(<nil>) [<nil>]",
		"toLabel": "absent", // a label isn't bindable, a line neither
		"self":    "self: <nil>(<nil>) -> a(" + *half.FromLabel + ") [<nil>]",
	} {
		if g := got(id); g != want {
			t.Errorf("%s: got %s, want %s", id, g, want)
		}
	}
}
