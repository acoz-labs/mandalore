// Command gen writes the synthetic PDFs that aren't printed by Chrome
// (print/print.sh): three from a Go PDF writer and one built by hand.
// It is a separate module under testdata, so its writer never enters the
// server's go.mod. Run from this directory: go run . (writes one level up).
package main

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"os"
	"strings"

	"github.com/go-pdf/fpdf"
	"golang.org/x/image/font/gofont/goregular"
)

const bread = "Rye dough behaves nothing like wheat dough. It never becomes smooth or elastic, and kneading it only makes a sticky mess. The structure comes from starches and gums rather than gluten, so the method is closer to mixing a thick paste than to working a dough."
const chain = "A dirty chain wears out the cassette and chainrings along with itself, and those parts cost far more than a chain. Grit mixed with old lubricant forms a grinding paste that eats metal every time you pedal."
const library = "The town's central library will stay open until eight in the evening on weekdays and open from eleven until four on Sundays, the council announced on Tuesday."
const survey = "The change follows a survey of more than nine hundred residents, two thirds of whom said they could not visit during the current hours because of work or school."
const cafe = "Our café opens at seven. Every morning we bake croissants, pains au chocolat and a crème brûlée tart that sells out before noon. Espresso costs 2.10 euros and a café crème 3.40."
const potato = "Картофель лучше всего хранится в тёмном, прохладном и сухом месте при температуре от двух до четырёх градусов."

func fixed(pdf *fpdf.Fpdf) {
	pdf.SetCreator("mandalore synthetic page set", false)
	pdf.SetProducer("go-pdf/fpdf", false)
	pdf.SetCreationDate(fixedTime)
	pdf.SetModificationDate(fixedTime)
}

func core() *fpdf.Fpdf {
	pdf := fpdf.New("P", "mm", "A4", "")
	fixed(pdf)
	pdf.SetTitle("Library hours", false)
	pdf.SetFont("Helvetica", "", 12)
	pdf.AddPage()
	pdf.SetFont("Helvetica", "B", 16)
	pdf.MultiCell(0, 8, "Library extends opening hours after survey", "", "L", false)
	pdf.SetFont("Helvetica", "", 12)
	pdf.MultiCell(0, 6, library, "", "L", false)
	pdf.Ln(4)
	pdf.MultiCell(0, 6, survey, "", "L", false)
	pdf.AddPage()
	pdf.MultiCell(0, 6, "The new hours will be reviewed after six months.", "", "L", false)
	return pdf
}

func utf8Font() *fpdf.Fpdf {
	pdf := fpdf.New("P", "mm", "A4", "")
	fixed(pdf)
	pdf.SetTitle("Café and potatoes", true)
	pdf.AddUTF8FontFromBytes("Go", "", goregular.TTF)
	pdf.SetFont("Go", "", 12)
	pdf.AddPage()
	pdf.MultiCell(0, 6, cafe, "", "L", false)
	pdf.Ln(4)
	pdf.MultiCell(0, 6, potato, "", "L", false)
	return pdf
}

func columns() *fpdf.Fpdf {
	pdf := fpdf.New("P", "mm", "A4", "")
	fixed(pdf)
	pdf.SetTitle("Two columns", false)
	pdf.SetFont("Helvetica", "", 11)
	pdf.AddPage()
	pdf.SetXY(20, 20)
	pdf.MultiCell(80, 5.5, bread, "", "L", false)
	pdf.SetXY(110, 20)
	pdf.MultiCell(80, 5.5, chain, "", "L", false)
	return pdf
}

// hand writes a small PDF by hand: a compressed content stream using TJ
// arrays with kerning, a hex string and an octal escape, and an
// incremental update that adds a second page, so the reader must follow
// two cross-reference sections.
func hand() []byte {
	var b bytes.Buffer
	offsets := map[int]int{}
	obj := func(n int, body string) {
		offsets[n] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", n, body)
	}
	stream := func(n int, content string) {
		var z bytes.Buffer
		w := zlib.NewWriter(&z)
		w.Write([]byte(content))
		w.Close()
		offsets[n] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n<< /Length %d /Filter /FlateDecode >>\nstream\n", n, z.Len())
		b.Write(z.Bytes())
		b.WriteString("\nendstream\nendobj\n")
	}
	xref := func(from int, nums []int, size int, prev int) {
		at := b.Len()
		b.WriteString("xref\n")
		for _, n := range nums {
			fmt.Fprintf(&b, "%d 1\n%010d 00000 n \n", n, offsets[n])
		}
		if prev >= 0 {
			fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R /Prev %d >>\nstartxref\n%d\n%%%%EOF\n", size, prev, at)
		} else {
			fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", size, at)
		}
		_ = from
	}
	b.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	obj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	obj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>")
	stream(4, "BT /F1 14 Tf 72 760 Td [(Kerned) -250 (text) -250 (s) 30 (urvives)] TJ 0 -24 Td <48657820737472696e6773> Tj 0 -24 Td (and an octal \\145scape.) Tj ET")
	obj(5, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	offsets[0] = 0
	first := b.Len()
	b.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for n := 1; n <= 5; n++ {
		fmt.Fprintf(&b, "%010d 00000 n \n", offsets[n])
	}
	fmt.Fprintf(&b, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", first)
	// Incremental update: a second page.
	obj(2, "<< /Type /Pages /Kids [3 0 R 6 0 R] /Count 2 >>")
	obj(6, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 5 0 R >> >> /Contents 7 0 R >>")
	stream(7, "BT /F1 12 Tf 72 760 Td (The second page was added by an incremental update.) Tj ET")
	xref(0, []int{2, 6, 7}, 8, first)
	return b.Bytes()
}

func main() {
	for name, pdf := range map[string]*fpdf.Fpdf{"pdf-go-core": core(), "pdf-go-utf8": utf8Font(), "pdf-go-columns": columns()} {
		if err := pdf.OutputFileAndClose("../" + name + ".pdf"); err != nil {
			fmt.Fprintln(os.Stderr, name, err)
			os.Exit(1)
		}
	}
	if err := os.WriteFile("../pdf-hand.pdf", hand(), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_ = strings.TrimSpace
}

var fixedTime = mustTime()
