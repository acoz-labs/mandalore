package extract

import (
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// pdfWith wraps objects (numbered from 1, object 1 the catalog) into a PDF
// with no cross-reference table, which PDFium rebuilds by scanning.
func pdfWith(objects ...string) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	for i, o := range objects {
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	b.WriteString("trailer\n<< /Root 1 0 R >>\n%%EOF\n")
	return b.Bytes()
}

func flateOf(n int) []byte {
	var b bytes.Buffer
	w, _ := flate.NewWriter(&b, flate.BestCompression)
	zero := make([]byte, 1<<20)
	for i := 0; i < n; i += len(zero) {
		_, _ = w.Write(zero)
	}
	_ = w.Close()
	return b.Bytes()
}

// formFanout is a PDF "billion laughs": a page draws form X1, and each
// form draws the next one fan times, levels deep; the last draws text.
func formFanout(levels, fan int, text string) []byte {
	objs := []string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 5 0 R >> /XObject << /X 6 0 R >> >> /Contents 4 0 R >>",
		"<< /Length 6 >>\nstream\n/X Do\nendstream", "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"}
	for i := 0; i < levels; i++ {
		c := strings.Repeat("/X Do ", fan)
		if i == levels-1 {
			c = text
		}
		res := fmt.Sprintf("<< /Font << /F1 5 0 R >> /XObject << /X %d 0 R >> >>", 7+i)
		objs = append(objs, fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 600 800] /Resources %s /Length %d >>\nstream\n%s\nendstream", res, len(c), c))
	}
	return pdfWith(objs...)
}

// onePage is a catalog, a page tree and one page with the given content.
func onePage(content string) []byte {
	return pdfWith("<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
}

// hostileInputs are note 12's resource attacks on the extractor: deep
// nesting, huge and looping structures, decompression bombs, quadratic
// HTML and floods of text. Each must end within the child's bounds, as
// text no longer than MaxText or as an error; which bound ended it is
// logged (note 12's build decisions list the table).
// The outcome each hostile input is held to.
const (
	text      = "text"         // text within MaxText, not truncated
	truncated = "truncated"    // text cut at MaxText and marked
	refused   = "refused"      // Kind "invalid": the parser refused it
	noText    = "no text"      // empty text
	overSize  = "limit size"   // a PDF over the page or text cap: no text
	overMem   = "limit memory" // ended by the child's memory bound
)

type hostile struct {
	name, mediaType string
	data            []byte
	want            string
}

func hostileInputs() []hostile {
	var flood strings.Builder
	flood.WriteString("BT /F1 8 Tf 10 TL 10 790 Td ")
	for i := 0; i < 75; i++ {
		fmt.Fprintf(&flood, "(line %02d of a page of flooding text, the same on each of six hundred pages) Tj T* ", i)
	}
	flood.WriteString("ET")
	pages600 := strings.TrimSuffix(strings.Repeat("3 0 R ", 600), " ")
	manyKids := strings.TrimSuffix(strings.Repeat("3 0 R ", 20000), " ")
	bomb := flateOf(512 << 20)
	page := "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>"
	font := "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"
	// xrefPDF is a one-page PDF whose cross-reference section and trailer
	// are replaced by tail.
	xrefPDF := func(tail string) []byte {
		body := "%PDF-1.7\n1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n2 0 obj << /Type /Pages /Kids [3 0 R] /Count 1 >> endobj\n3 0 obj << /Type /Page /Parent 2 0 R /MediaBox [0 0 10 10] >> endobj\n"
		return []byte(body + tail)
	}
	return []hostile{
		{"pdf: array nested 200,000 deep", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R /X " + strings.Repeat("[", 200000) + " >>"), refused},
		{"pdf: dictionary nested 100,000 deep", "application/pdf", pdfWith("<< /Type /Catalog /X " + strings.Repeat("<< /A ", 100000) + strings.Repeat(">> ", 100000) + " >>"), refused},
		{"pdf: stream declaring 2 GiB", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 10 10] /Contents 4 0 R >>", "<< /Length 2147483647 >>\nstream\nBT ET\nendstream"), noText},
		{"pdf: page tree that contains itself", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [2 0 R] /Count 1 >>"), refused},
		{"pdf: objects that refer to each other", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>", "3 0 R", "2 0 R"), refused},
		{"pdf: 512 MiB decompression bomb", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 10 10] /Contents 4 0 R >>",
			fmt.Sprintf("<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream", len(bomb), bomb)), noText},
		{"pdf xref: a chain that loops", "application/pdf", xrefPDF("xref\n0 2\n0000000000 65535 f \n0000000009 00000 n \ntrailer << /Size 2 /Root 1 0 R /Prev 200 >>\nstartxref\n200\n%%EOF\n"), noText},
		{"pdf xref: startxref past the end of the file", "application/pdf", xrefPDF("startxref\n99999999\n%%EOF\n"), refused},
		{"pdf xref: entries pointing outside the file", "application/pdf", xrefPDF("xref\n0 4\n0000000000 65535 f \n9999999999 00000 n \n9999999998 00000 n \n9999999997 00000 n \ntrailer << /Size 4 /Root 1 0 R >>\nstartxref\n180\n%%EOF\n"), noText},
		{"pdf xref: a table declaring two billion entries", "application/pdf", xrefPDF("xref\n0 2147483647\n0000000000 65535 f \ntrailer << /Size 2147483647 /Root 1 0 R >>\nstartxref\n180\n%%EOF\n"), noText},
		{"pdf xref: a stream with field widths of 2^31", "application/pdf", xrefPDF("4 0 obj << /Type /XRef /Size 5 /W [2147483647 2147483647 2147483647] /Root 1 0 R /Length 3 >>\nstream\nabc\nendstream endobj\nstartxref\n180\n%%EOF\n"), noText},
		{"pdf: 20,000 pages, over the page cap", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>",
			"<< /Type /Pages /Kids ["+manyKids+"] /Count 1000000 >>", page,
			"<< /Length 34 >>\nstream\nBT /F1 12 Tf 1 1 Td (page) Tj ET\nendstream", font), overSize},
		{"pdf: 600 pages, over 2 MiB of text", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>",
			"<< /Type /Pages /Kids ["+pages600+"] /Count 600 >>", page,
			fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", flood.Len(), flood.String()), font), overSize},
		{"pdf: forms drawing forms, ten times twelve deep, ending in text", "application/pdf", formFanout(12, 10, "BT /F1 1 Tf 1 1 Td (a) Tj ET"), overMem},
		{"pdf: forms drawing forms, ten times twelve deep, ending in a line", "application/pdf", formFanout(12, 10, "0 0 m 1 1 l S"), overMem},
		{"pdf: forms drawing forms, twice thirty deep", "application/pdf", formFanout(30, 2, "BT /F1 1 Tf 1 1 Td (a) Tj ET"), overMem},
		{"pdf: random bytes", "application/pdf", bytes.Repeat([]byte{0x8f, 0x12, 0xff, 0x00, 0x7a}, 1<<20), refused},
		{"pdf: cut off half way", "application/pdf", onePage("BT /F1 12 Tf 72 700 Td (half) Tj ET")[:150], refused},
		{"html: 200,000 nested elements", "text/html", []byte(strings.Repeat("<div>", 200000) + "deep"), refused},
		{"html: formatting elements reopened in every paragraph", "text/html", []byte(func() string {
			var b strings.Builder
			for i := 0; i < 5000; i++ {
				fmt.Fprintf(&b, "<b id=%d>", i)
			}
			b.WriteString(strings.Repeat("<p>x", 5000))
			return b.String()
		}()), refused},
		{"html: formatting elements reopened, kept under the depth limit", "text/html", []byte(func() string {
			var b strings.Builder
			for i := 0; i < 400; i++ {
				fmt.Fprintf(&b, "<b id=%d>", i)
			}
			b.WriteString(strings.Repeat("<p>x", 20000))
			return b.String()
		}()), text},
		{"html: one 9 MiB paragraph", "text/html", []byte("<p>" + strings.Repeat("word ", 9<<20/5)), truncated},
		{"html: an element with 500,000 attributes", "text/html", []byte("<p " + strings.Repeat("a=b ", 500000) + ">x</p>"), text},
		{"markdown: 10 MiB of headings", "text/markdown", bytes.Repeat([]byte("# heading\n"), 1<<20), truncated},
		{"text: 10 MiB of form feeds and NULs", "text/plain", bytes.Repeat([]byte("\f\x00"), 5<<20), noText},
	}
}

// TestHostileInputsEndWithinBounds runs each hostile input through the
// real child and holds it to its outcome. A PDF never yields partial
// text: one over the page or text cap fails (the requester's condition
// on PDFium). Each ends within the extraction deadline; time is asserted
// here because this runs only in bin/ci's plain-build step.
func TestHostileInputsEndWithinBounds(t *testing.T) {
	plainBuildOnly(t)
	r := testRunner(t)
	if err := r.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, c := range hostileInputs() {
		start := time.Now()
		got, err := r.Extract(context.Background(), c.mediaType, c.data)
		took := time.Since(start)
		if took > Timeout+5*time.Second {
			t.Errorf("%s: took %v, past the %v deadline", c.name, took, Timeout)
		}
		var e *Error
		errors.As(err, &e)
		outcome := ""
		switch {
		case err == nil && got.Truncated:
			outcome = truncated
		case err == nil && got.Text == "":
			outcome = noText
		case err == nil:
			outcome = text
		case e != nil && e.Kind == "invalid":
			outcome = refused
		case e != nil && e.Kind == "limit":
			outcome = "limit " + e.Bound
		}
		if err == nil && (len(got.Text) > MaxText || !utf8.ValidString(got.Text)) {
			t.Errorf("%s: %d bytes of text, valid UTF-8 %v", c.name, len(got.Text), utf8.ValidString(got.Text))
		}
		if outcome != c.want {
			t.Errorf("%s: ended as %q (%v), want %q", c.name, outcome, err, c.want)
		}
		t.Logf("%-62s %-12s %d bytes (%v)", c.name, outcome, len(got.Text), took.Round(time.Millisecond))
	}
}

// The vendored module is the one pinned, and SHA256SUMS (which bin/ci
// checks) names the same hash.
func TestVendoredPDFiumMatchesItsPin(t *testing.T) {
	if !moduleVerified() {
		t.Fatal("pdfium/pdfium.wasm doesn't match pdfiumSHA256")
	}
	sums, err := os.ReadFile("pdfium/SHA256SUMS")
	if err != nil {
		t.Fatal(err)
	}
	if string(sums) != pdfiumSHA256+"  pdfium.wasm\n" {
		t.Fatalf("SHA256SUMS is %q, want the pinned hash", sums)
	}
	saved := pdfiumModule
	defer func() { pdfiumModule = saved }()
	pdfiumModule = append([]byte{}, saved...)
	pdfiumModule[len(pdfiumModule)/2] ^= 1
	if _, err := pdfText([]byte("%PDF-1.4"), ""); !errors.Is(err, errModule) {
		t.Fatalf("a changed module ran: %v", err)
	}
}
