package config

import (
	"testing"

	"github.com/caarlos0/env/v11"
)

// No deployment sets MF_SUBSCRIPTIONS_URL, so the default must be the live service's address.
func TestSubscriptionsURLDefault(t *testing.T) {
	var c SubscriptionsConfig
	if err := env.ParseWithOptions(&c, env.Options{Environment: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	if want := "http://subscription-api.subscriptions.svc.cluster.local:4000"; c.URL != want {
		t.Fatalf("default URL = %q, want %q", c.URL, want)
	}
}
