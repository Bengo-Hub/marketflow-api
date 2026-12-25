package campaigns

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRecapContentDefaults(t *testing.T) {
	channels, content, err := recapContent(SendRecapInput{Year: 2026}, "broadcast_year_recap_v1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(channels, ",") != "sms,email" {
		t.Errorf("channels = %v", channels)
	}
	sms := content["sms"].(map[string]any)["body"].(string)
	email := content["email"].(map[string]any)
	for _, text := range []string{sms, email["body"].(string)} {
		if !strings.Contains(text, "{link}") || !strings.Contains(text, "2026") {
			t.Errorf("default %q must carry {link} and the year written in", text)
		}
		if strings.Contains(text, "{year}") {
			t.Errorf("default %q uses {year}, which is the new year in January", text)
		}
	}
	if !strings.Contains(email["subject"].(string), "2026") {
		t.Errorf("subject = %q", email["subject"])
	}
}

func TestRecapContentChecks(t *testing.T) {
	cases := []struct {
		name string
		in   SendRecapInput
		want error
	}{
		{"sms without the link", SendRecapInput{Year: 2026, Channels: []string{"sms"}, SMS: "Your year is ready"}, ErrRecapNoLink},
		{"email without the link", SendRecapInput{Year: 2026, Channels: []string{"email"}, EmailBody: "Thanks"}, ErrRecapNoLink},
		{"whatsapp waits for its template", SendRecapInput{Year: 2026, Channels: []string{"whatsapp"}}, ErrRecapWhatsApp},
		{"an unknown channel", SendRecapInput{Year: 2026, Channels: []string{"push"}}, ErrRecapChannel},
		{"own text with the link", SendRecapInput{Year: 2026, Channels: []string{" SMS ", "sms"}, SMS: "Hi {first_name}: {link}"}, nil},
	}
	for _, c := range cases {
		channels, content, err := recapContent(c.in, "")
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
			continue
		}
		if c.want == nil {
			if len(channels) != 1 || channels[0] != "sms" {
				t.Errorf("%s: channels = %v", c.name, channels)
			}
			if got := content["sms"].(map[string]any)["body"]; got != "Hi {first_name}: {link}" {
				t.Errorf("%s: body = %v", c.name, got)
			}
		}
	}
}

func TestSendRecapNeedsTheLinkKey(t *testing.T) {
	s := &Service{}
	if _, err := s.SendRecap(context.Background(), SendRecapInput{}); !errors.Is(err, ErrRecapOff) {
		t.Errorf("SendRecap without the key = %v, want ErrRecapOff", err)
	}
}

// With its template approved, WhatsApp sends the template and puts the link on its button.
func TestRecapContentWhatsApp(t *testing.T) {
	channels, content, err := recapContent(SendRecapInput{Year: 2026, Channels: []string{"whatsapp"}}, "broadcast_year_recap_v1")
	if err != nil {
		t.Fatal(err)
	}
	if len(channels) != 1 || channels[0] != "whatsapp" {
		t.Fatalf("channels = %v", channels)
	}
	wa := content["whatsapp"].(map[string]any)
	if wa["template"] != "broadcast_year_recap_v1" {
		t.Errorf("template = %v", wa["template"])
	}
	if b := wa["buttons"].([]string); len(b) != 1 || b[0] != "link_path" {
		t.Errorf("buttons = %v, want the link on the button", b)
	}
	if _, ok := wa["message"]; ok {
		t.Error("a WhatsApp template carries no text of its own")
	}
}

func TestRecapOptions(t *testing.T) {
	season := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	o := (&Service{recapLinks: true}).RecapOptions(season)
	if !o.Open || o.Year != 2026 || strings.Join(o.Channels, ",") != "sms,email" {
		t.Errorf("in season without the template = %+v", o)
	}
	o = (&Service{recapLinks: true, recapWhatsApp: "broadcast_year_recap_v1"}).RecapOptions(season)
	if strings.Join(o.Channels, ",") != "sms,email,whatsapp" {
		t.Errorf("with the template = %+v", o)
	}
	if o := (&Service{}).RecapOptions(season); o.Open {
		t.Errorf("without the link key sends are not open: %+v", o)
	}
	if o := (&Service{recapLinks: true}).RecapOptions(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)); o.Open || o.Year != 0 {
		t.Errorf("out of season = %+v", o)
	}
}
