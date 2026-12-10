package leads

import (
	"bytes"
	"testing"
	"time"

	"github.com/Bengo-Hub/reports"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/google/uuid"
)

func TestLeadsReportRendersPDFAndExcel(t *testing.T) {
	first, phone, interest := "Cheryl", "+254700000000", "Kids coding"
	status := "new"
	leads := []*ent.Lead{
		{ID: uuid.New(), FirstName: &first, Phone: &phone, Interest: &interest, Source: "meta_ad", Status: "new", Score: 72, CreatedAt: time.Date(2026, 12, 8, 19, 30, 0, 0, time.UTC)},
		{ID: uuid.New(), Source: "organic", Status: "contacted", CreatedAt: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)},
	}
	rep := leadsReport(&ent.Tenant{Name: "Digitika"}, leads, ListInput{Status: &status, Search: "kids"}, true, time.Now().UTC())

	if len(rep.Sections) != 1 || len(rep.Sections[0].Rows) != 2 {
		t.Fatalf("want one table with 2 rows, got %+v", rep.Sections)
	}
	if got := rep.Sections[0].Rows[0][0]; got != reports.Text("Cheryl") {
		t.Fatalf("name cell = %+v", got)
	}
	if rep.Sections[0].Note == "" {
		t.Fatal("a capped export must say so in the note")
	}
	if len(rep.Meta) != 2 {
		t.Fatalf("meta should carry status and search, got %v", rep.Meta)
	}

	pdf, mime, err := reports.Generate(rep, reports.FormatPDF)
	if err != nil || mime != "application/pdf" || !bytes.HasPrefix(pdf, []byte("%PDF")) {
		t.Fatalf("pdf: mime=%q err=%v", mime, err)
	}
	if _, _, err := reports.Generate(rep, reports.FormatXLSX); err != nil {
		t.Fatalf("xlsx: %v", err)
	}
}

func TestValidHex(t *testing.T) {
	for s, want := range map[string]bool{"#fff": true, "#1A2b3C": true, "fff": false, "#ggg": false, "": false} {
		if validHex(s) != want {
			t.Errorf("validHex(%q) != %v", s, want)
		}
	}
}
