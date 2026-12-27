package whatsapppool

import (
	"testing"

	"github.com/google/uuid"
)

func TestMatchNames(t *testing.T) {
	mk := func(slug, name, person string) candidate {
		return candidate{id: uuid.New(), slug: slug, names: []string{name}, people: []string{person}}
	}
	all := []candidate{
		mk("1", "Akinyi Health & Glow", "Akinyi Obuya"),
		mk("2", "Mr. Brian K FBO", "Brian Kariba"),
		mk("3", "Zawadi FBO", "Zawadi Atieno"),
		mk("4", "FBO 254200000004", "Otieno Paul Ouma"),
		mk("5", "Brian Wellness", "Brian Mutiso"),
	}
	for text, want := range map[string]struct {
		sure  string
		maybe string
	}{
		"Akinyi Obuya":       {sure: "1"},
		"  akinyi   OBUYA. ": {sure: "1"},
		"Hi, I want to talk to Akinyi Obuya please":  {sure: "1"},
		"hello, is Akinyi Obuya there? I saw a post": {sure: "1"},
		"Akinyi":                                {sure: "1"},
		"habari Akinyi":                         {sure: "1"},
		"akinyi health and glow":                {sure: "1"},
		"Brian Kariba":                          {sure: "2"},
		"Brian":                                 {maybe: "25"},
		"Zawadi":                                {sure: "3"},
		"Akinyi Obuyo":                          {maybe: "1"}, // one letter wrong: ask first
		"Zawadi how much is gel":                {maybe: "3"},
		"I am Akinyi":                           {maybe: "1"}, // may be their own name
		"my name is Brian Kariba":               {maybe: "2"},
		"Paul":                                  {sure: "4"},
		"hello":                                 {},
		"forever living products":               {},
		"I want something to make my skin glow": {},
		"do you have aloe gel?":                 {},
		"Mary Wambui":                           {},
		"":                                      {},
	} {
		sure, maybe := matchNames(text, all)
		got, list := "", ""
		if sure != nil {
			got = sure.slug
		}
		for _, c := range maybe {
			list += c.slug
		}
		if got != want.sure || list != want.maybe {
			t.Errorf("%q: sure %q maybe %q, want %+v", text, got, list, want)
		}
	}
}

func TestOneSlip(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"wanjiru", "wanjir", true}, {"wanjiru", "wanjriu", true}, {"wanjiru", "wanjaru", true}, {"wanjiru", "wonjaru", false}, {"mary", "mary", false}, {"mary", "mari", false}} {
		if got := oneSlip(c.a, c.b); got != c.want {
			t.Errorf("%s/%s: %v", c.a, c.b, got)
		}
	}
}
