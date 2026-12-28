package custom_agents

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func okConfig() AutopilotConfig {
	return AutopilotConfig{OfferingIDs: []string{"o1"}, Objective: "whatsapp", Cadence: "weekly", Weekday: 1, Time: "09:00",
		Platforms: []string{"facebook"}, AccountIDs: []string{"a1"}, CreditCap: 200}
}

func TestAutopilotValidateDefaults(t *testing.T) {
	c := okConfig()
	if err := c.Validate(false); err != nil {
		t.Fatal(err)
	}
	if c.Approval != ApproveEach || c.Languages[0] != "en" || c.VideoTiers[0] != "template" {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestAutopilotValidateGuards(t *testing.T) {
	c := okConfig()
	c.Approval = AutoPublish
	if err := c.Validate(false); !errors.Is(err, ErrAutoPublishNotAllowed) {
		t.Fatalf("auto-publish without the feature: %v", err)
	}
	c = okConfig()
	c.Approval = AutoPublish
	if err := c.Validate(true); err != nil || c.VetoHours != DefaultVeto {
		t.Fatalf("auto-publish with the feature gets the default veto: %v %+v", err, c)
	}
	c = okConfig()
	c.Paid, c.PerAdBudget, c.MonthlyAdCap, c.PeriodDays = true, 5000, 3000, 7
	if err := c.Validate(false); err == nil || !strings.Contains(err.Error(), "above the monthly ceiling") {
		t.Fatalf("per-ad above ceiling: %v", err)
	}
	c = okConfig()
	c.Objective, c.Cadence, c.Time, c.CreditCap = "engagement", "hourly", "9am", 0
	err := c.Validate(false)
	for _, want := range []string{"objective", "cadence", "HH:MM", "credit ceiling"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("missing %q in %v", want, err)
		}
	}
}

func TestEnvelopeAndCredits(t *testing.T) {
	c := okConfig()
	c.Paid, c.PerAdBudget, c.MonthlyAdCap = true, 2000, 5000
	if !c.WithinEnvelope(3000) || c.WithinEnvelope(3001) {
		t.Fatal("the envelope must allow exactly up to the ceiling")
	}
	if !c.CreditsFit(150, 50) || c.CreditsFit(151, 50) {
		t.Fatal("credit ceiling")
	}
	// A boost sized in the wizard is held to the same ceiling.
	if !c.FitsMonth(1000, 4000) || c.FitsMonth(1001, 4000) {
		t.Fatal("a boost's own budget must fit the month")
	}
	organic := okConfig()
	if !organic.FitsMonth(1_000_000, 1_000_000) {
		t.Fatal("an organic agent sets no ad ceiling")
	}
	broken := okConfig()
	broken.Paid = true
	if broken.FitsMonth(0, 1) {
		t.Fatal("a paid agent without a ceiling fits nothing")
	}
	if SpendUnits(3000.01) != 3001 || SpendUnits(3000) != 3000 || SpendUnits(-5) != 0 {
		t.Fatal("spend rounds up to whole units")
	}
}

// The end date is the agent's last day in the tenant's zone.
func TestAutopilotEnded(t *testing.T) {
	eat := time.FixedZone("EAT", 3*3600)
	c := okConfig()
	if c.Ended(time.Now(), eat) {
		t.Fatal("no end date never ends")
	}
	c.EndDate = "2026-11-30"
	if c.Ended(time.Date(2026, 11, 30, 23, 59, 0, 0, eat), eat) {
		t.Fatal("the end date itself still runs")
	}
	if !c.Ended(time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC), eat) {
		t.Fatal("midnight in the tenant's zone ends it, whatever the server's zone")
	}
}

// The default veto window is 4 hours (owner 2026-11-14) and config may move it only inside the
// allowed range.
func TestSetDefaultVeto(t *testing.T) {
	old := DefaultVeto
	t.Cleanup(func() { DefaultVeto = old })
	SetDefaultVeto(6)
	if DefaultVeto != 6 {
		t.Fatalf("default: %d", DefaultVeto)
	}
	for _, bad := range []int{0, -1, MaxVetoHours + 1} {
		SetDefaultVeto(bad)
		if DefaultVeto != 6 {
			t.Fatalf("%d must be ignored, default is %d", bad, DefaultVeto)
		}
	}
	c := okConfig()
	c.Approval, c.VetoHours = AutoPublish, MaxVetoHours+1
	if err := c.Validate(true); err == nil || !strings.Contains(err.Error(), "veto window") {
		t.Fatalf("a window past the maximum: %v", err)
	}
}

// The tenant's hold categories match an offering's category or type, without regard to case.
func TestHeldCategory(t *testing.T) {
	hold := HoldCategories(&ent.Tenant{Metadata: map[string]any{HoldCategoriesKey: []any{" Alcohol", "services"}}})
	if len(hold) != 2 || hold[0] != "alcohol" {
		t.Fatalf("hold: %v", hold)
	}
	if got := HeldCategory(hold, map[string]any{"category": "ALCOHOL"}); got != "alcohol" {
		t.Fatalf("category: %q", got)
	}
	if got := HeldCategory(hold, map[string]any{"type": "services"}); got != "services" {
		t.Fatalf("type: %q", got)
	}
	if got := HeldCategory(hold, map[string]any{"category": "skin care"}); got != "" {
		t.Fatalf("not held: %q", got)
	}
	if len(HoldCategories(nil)) != 0 {
		t.Fatal("no tenant, no hold")
	}
}

// The CPL stop gets a three-day window when none is set, and a window past two weeks is refused.
func TestStopCPLWindow(t *testing.T) {
	c := okConfig()
	c.StopCPL = 300
	if err := c.Validate(false); err != nil || c.StopCPLDays != DefaultStopCPLDays || c.StopWindow() != 3 {
		t.Fatalf("default window: %v %+v", err, c)
	}
	c.StopCPLDays = MaxStopCPLDays + 1
	if err := c.Validate(false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a window past two weeks must be refused: %v", err)
	}
	if (AutopilotConfig{}).StopWindow() != DefaultStopCPLDays {
		t.Fatal("an unset window reads as the default")
	}
}
