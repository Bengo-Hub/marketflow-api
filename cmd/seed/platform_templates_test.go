package main

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/flp"
)

// The Forever templates are platform templates too: they are seeded whatever the anchor tenant
// is (the anchor, codevertex, is not a Forever tenant; 2026-12-02).
func TestForeverPlatformTemplatesSeeded(t *testing.T) {
	if !seedsPlatformTemplate(flp.BusinessType) || !seedsPlatformTemplate("") {
		t.Fatal("a platform template was skipped")
	}
	n := 0
	for _, s := range defaultSequences() {
		if s.BusinessType == flp.BusinessType && seedsPlatformTemplate(s.BusinessType) {
			n++
		}
	}
	for _, c := range defaultCampaignTemplates() {
		if c.BusinessType == flp.BusinessType && seedsPlatformTemplate(c.BusinessType) {
			n++
		}
	}
	if n == 0 {
		t.Fatal("no Forever template would be seeded")
	}
}
