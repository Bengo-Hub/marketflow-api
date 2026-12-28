package whatsapppool

import (
	"testing"

	"github.com/google/uuid"
)

func testBusinesses() []candidate {
	mk := func(slug, name, person string) candidate {
		return candidate{id: uuid.New(), slug: slug, names: []string{name}, people: []string{person}}
	}
	return []candidate{
		mk("1", "Akinyi Health & Glow", "Akinyi Obuya"),
		mk("2", "Mr. Brian K FBO", "Brian Kariba"),
		mk("3", "Zawadi FBO", "Zawadi Atieno"),
		mk("4", "FBO 254200000004", "Otieno Paul Ouma"),
		mk("5", "Brian Wellness", "Brian Mutiso"),
	}
}

// A person in a chat with Akinyi writes; only a call for somebody else moves or interrupts it.
func TestAnotherBusinessCalledInAChat(t *testing.T) {
	all := testBusinesses()
	for text, want := range map[string]struct {
		sure  string
		maybe string
	}{
		"Hello Zawadi": {sure: "3"},
		"hello zawadi, how much is the aloe gel?":    {sure: "3"},
		"Good morning Zawadi Atieno how are you":     {sure: "3"},
		"I want to talk to Brian Kariba please":      {sure: "2"},
		"naomba kuongea na Zawadi":                   {sure: "3"},
		"Hello Brian":                                {maybe: "25"},
		"Hello Zawadu":                               {maybe: "3"}, // one letter wrong: ask
		"Zawadi":                                     {maybe: "3"}, // may answer "what is your name?"
		"Zawadi Atieno":                              {maybe: "3"},
		"thank you Zawadi":                           {maybe: "3"},
		"Hello Akinyi":                               {},
		"Akinyi":                                     {},
		"I am Zawadi":                                {},
		"Hello, its Zawadi":                          {},
		"Hi Zawadi here":                             {},
		"Hello Zawadi Atieno here":                   {},
		"good morning from Zawadi":                   {},
		"can we talk about Zawadi":                   {},
		"my neighbour Zawadi Atieno bought this gel": {},
		"I need the gel Zawadi uses":                 {},
		"Zawadi Mutiso":                              {}, // no one business has both
		"hello":                                      {},
		"how much is the gel?":                       {},
		"ok thank you":                               {},
		"2":                                          {},
		"":                                           {},
	} {
		sure, maybe := another(text, all, all[0].id)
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
	// "Hello Brian" to somebody already talking to a Brian is not a call for the other one.
	if sure, maybe := another("Hello Brian", all, all[1].id); sure != nil || len(maybe) > 0 {
		t.Errorf("greeting the current business: %v %v", sure, maybe)
	}
}

func TestMatchNames(t *testing.T) {
	all := testBusinesses()
	for text, want := range map[string]struct {
		sure  string
		maybe string
	}{
		"Akinyi Obuya":       {sure: "1"},
		"  akinyi   OBUYA. ": {sure: "1"},
		"Hi, I want to talk to Akinyi Obuya please":  {sure: "1"},
		"hello, is Akinyi Obuya there? I saw a post": {sure: "1"},
		"Akinyi":                  {sure: "1"},
		"habari Akinyi":           {sure: "1"},
		"akinyi health and glow":  {sure: "1"},
		"Brian Kariba":            {sure: "2"},
		"Brian":                   {maybe: "25"},
		"Zawadi":                  {sure: "3"},
		"Akinyi Obuyo":            {maybe: "1"}, // one letter wrong: ask first
		"Zawadi how much is gel":  {maybe: "3"},
		"I am Akinyi":             {maybe: "1"}, // may be their own name
		"my name is Brian Kariba": {maybe: "2"},
		// Their own surname is an owner's too, or one letter off it: nobody is named.
		"I'd like to talk to one of the products distributors and my name is Njeri Autma": {},
		"my name is Njeri Ouma":                          {},
		"my name is Njeri Ouma, I want to talk to Paul":  {maybe: "4"},
		"I am Njeri Ouma and I want Akinyi Obuya please": {sure: "1"},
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

func TestWantsAnyone(t *testing.T) {
	for text, want := range map[string]bool{
		"I'd like to talk to one of the products distributors and my name is Njeri Autma": true,
		"Any distributor": true,
		"any available Forever distributor in Kisumu?": true,
		"Anyone available":                               true,
		"is there anybody I can talk to":                 true,
		"I need a distributor":                           true,
		"connect me with a wellness coach please":        true,
		"I want to become a Forever distributor":         true,
		"can I talk to someone":                          true,
		"can I talk to someone who sells aloe gel":       true,
		"nataka kuongea na mtu yeyote":                   true,
		"natafuta distributor":                           true,
		"someone told me about the gel":                  false,
		"I want to talk to someone called Mary Wambui":   false,
		"looking for a distributor named Mary":           false,
		"my distributor is not answering":                false,
		"hello":                                          false,
		"how much is the gel?":                           false,
		"do you have any aloe gel for a skin infection?": false,
		"Mary Wambui":                                    false,
		"":                                               false,
	} {
		if got := wantsAnyone(text); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}

func TestOnlyGreets(t *testing.T) {
	for text, want := range map[string]bool{
		"Hello Zawadi":                    true,
		"hello\nZawadi Atieno":            true,
		"Zawadu":                          true,
		"Hi Zawadi, how are you?":         true,
		"2542 0000 0004":                  true,
		"Hello Zawadi, price of the gel?": false,
		"Do you have products?":           false,
		"Hello Zawadi 2 bottles":          false,
	} {
		if got := OnlyGreets(text, "Zawadi Atieno"); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
	if !OnlyGreets("Glow Wellness Shop", "Glow Wellness Shop") {
		t.Error("a tapped business name is only a greeting")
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
