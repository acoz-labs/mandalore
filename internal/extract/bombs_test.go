package extract

import (
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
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
func hostileInputs() []struct {
	name, mediaType string
	data            []byte
	truncated       bool // the text must come back cut at MaxText
} {
	var flood strings.Builder
	flood.WriteString("BT /F1 8 Tf 10 TL 10 790 Td ")
	for i := 0; i < 75; i++ {
		fmt.Fprintf(&flood, "(line %02d of a page of flooding text, the same on each of six hundred pages) Tj T* ", i)
	}
	flood.WriteString("ET")
	pages600 := strings.TrimSuffix(strings.Repeat("3 0 R ", 600), " ")
	manyKids := strings.TrimSuffix(strings.Repeat("3 0 R ", 20000), " ")
	bomb := flateOf(512 << 20)
	return []struct {
		name, mediaType string
		data            []byte
		truncated       bool
	}{
		{"pdf: array nested 200,000 deep", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R /X " + strings.Repeat("[", 200000) + " >>"), false},
		{"pdf: dictionary nested 100,000 deep", "application/pdf", pdfWith("<< /Type /Catalog /X " + strings.Repeat("<< /A ", 100000) + strings.Repeat(">> ", 100000) + " >>"), false},
		{"pdf: stream declaring 2 GiB", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 10 10] /Contents 4 0 R >>", "<< /Length 2147483647 >>\nstream\nBT ET\nendstream"), false},
		{"pdf: page tree that contains itself", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [2 0 R] /Count 1 >>"), false},
		{"pdf: objects that refer to each other", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>", "3 0 R", "2 0 R"), false},
		{"pdf: cross-reference chain that loops", "application/pdf", []byte("%PDF-1.7\n1 0 obj << /Type /Catalog >> endobj\nxref\n0 2\n0000000000 65535 f \n0000000009 00000 n \ntrailer << /Size 2 /Root 1 0 R /Prev 45 >>\nstartxref\n45\n%%EOF\n"), false},
		{"pdf: 512 MiB decompression bomb", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 10 10] /Contents 4 0 R >>",
			fmt.Sprintf("<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream", len(bomb), bomb)), false},
		{"pdf: 20,000 pages declaring a million", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>",
			"<< /Type /Pages /Kids ["+manyKids+"] /Count 1000000 >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 10 10] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
			"<< /Length 34 >>\nstream\nBT /F1 12 Tf 1 1 Td (page) Tj ET\nendstream", "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"), false},
		{"pdf: 600 pages, more than 2 MiB of text", "application/pdf", pdfWith("<< /Type /Catalog /Pages 2 0 R >>",
			"<< /Type /Pages /Kids ["+pages600+"] /Count 600 >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
			fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", flood.Len(), flood.String()), "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"), true},
		{"pdf: random bytes", "application/pdf", bytes.Repeat([]byte{0x8f, 0x12, 0xff, 0x00, 0x7a}, 1<<20), false},
		{"pdf: cut off half way", "application/pdf", onePage("BT /F1 12 Tf 72 700 Td (half) Tj ET")[:150], false},
		{"html: 200,000 nested elements", "text/html", []byte(strings.Repeat("<div>", 200000) + "deep"), false},
		{"html: formatting elements reopened in every paragraph", "text/html", []byte(func() string {
			var b strings.Builder
			for i := 0; i < 5000; i++ {
				fmt.Fprintf(&b, "<b id=%d>", i)
			}
			b.WriteString(strings.Repeat("<p>x", 5000))
			return b.String()
		}()), false},
		{"html: formatting elements reopened, kept under the depth limit", "text/html", []byte(func() string {
			var b strings.Builder
			for i := 0; i < 400; i++ {
				fmt.Fprintf(&b, "<b id=%d>", i)
			}
			b.WriteString(strings.Repeat("<p>x", 20000))
			return b.String()
		}()), false},
		{"html: one 9 MiB paragraph", "text/html", []byte("<p>" + strings.Repeat("word ", 9<<20/5)), true},
		{"html: an element with 500,000 attributes", "text/html", []byte("<p " + strings.Repeat("a=b ", 500000) + ">x</p>"), false},
		{"markdown: 10 MiB of headings", "text/markdown", bytes.Repeat([]byte("# heading\n"), 1<<20), true},
		{"text: 10 MiB of form feeds and NULs", "text/plain", bytes.Repeat([]byte("\f\x00"), 5<<20), false},
	}
}

func TestHostileInputsEndWithinBounds(t *testing.T) {
	plainBuildOnly(t)
	r := testRunner(t)
	if err := r.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, c := range hostileInputs() {
		got, err := r.Extract(context.Background(), c.mediaType, c.data)
		var e *Error
		switch {
		case err == nil:
			if len(got.Text) > MaxText || !utf8.ValidString(got.Text) {
				t.Errorf("%s: %d bytes of text, valid UTF-8 %v", c.name, len(got.Text), utf8.ValidString(got.Text))
			}
			if c.truncated && !got.Truncated {
				t.Errorf("%s: not marked truncated", c.name)
			}
			t.Logf("%-56s text, %d bytes, %d pages, truncated %v", c.name, len(got.Text), got.Pages, got.Truncated)
		case errors.As(err, &e) && e.Kind == "limit":
			if c.truncated {
				t.Errorf("%s: want truncated text, got %v", c.name, err)
			}
			t.Logf("%-56s stopped by its %s bound", c.name, e.Bound)
		case errors.As(err, &e) && (e.Kind == "invalid" || e.Kind == "failed"):
			if c.truncated {
				t.Errorf("%s: want truncated text, got %v", c.name, err)
			}
			t.Logf("%-56s refused: %s", c.name, e.Message)
		default:
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
