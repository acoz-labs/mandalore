package searchindex

import (
	"reflect"
	"testing"
)

// Sections split extracted text at headings and page breaks, carrying the
// heading path; an escaped content line is never a heading.
func TestSections(t *testing.T) {
	text := "intro line\n# Garden\nbeds\n## Watering\nevening\n\\# not a heading\n# Shed\ntools\fpage two"
	got := Sections(text)
	want := []Section{
		{Path: "", Page: 1, Text: "intro line"},
		{Path: "Garden", Page: 1, Text: "Garden\nbeds"},
		{Path: "Garden › Watering", Page: 1, Text: "Watering\nevening\n\\# not a heading"},
		{Path: "Shed", Page: 1, Text: "Shed\ntools"},
		{Path: "Shed", Page: 2, Text: "page two"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if got := Sections("### Deep first\nx"); len(got) != 1 || got[0].Path != "Deep first" {
		t.Fatalf("a first heading below level 1: %+v", got)
	}
}

func TestOnlyRecordsAndJournalAreEmbedded(t *testing.T) {
	for class, want := range map[string]bool{ClassRecord: true, ClassJournal: true, ClassAttachment: false, ClassChaincode: false, ClassAdopted: false} {
		if Embedded(class) != want {
			t.Errorf("%s embedded: %v", class, Embedded(class))
		}
	}
}
