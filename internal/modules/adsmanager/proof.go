package adsmanager

import (
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// LaunchProof is what a boost's launch shows about the account and the Page it ran on. Some things
// Meta tells nobody who only reads: whether the Page has a WhatsApp number, whether Facebook still
// wants the owner to confirm who they are. The ads set-up page reads them here.
type LaunchProof struct {
	At time.Time
	// AdAccount is the connected account it ran on.
	AdAccount string
	// WhatsAppPage is the connected Page whose ad set that opens a WhatsApp chat Meta took: it takes
	// none for a Page without a linked number.
	WhatsAppPage string
	// AdSet and Creative are parts Meta made, enough to test an ad with (meta.Client.TestAd).
	AdSet, Creative string
}

// ProofOf reads a campaign's kept launch.
func ProofOf(c *ent.Campaign) LaunchProof {
	l := launchOf(c)
	p := LaunchProof{At: c.CreatedAt, AdAccount: l.Plan.AdAccountConnID, AdSet: l.State.AdSetID, Creative: l.State.CreativeID}
	if p.AdSet != "" && opensWhatsApp(l.Plan.Objective) {
		p.WhatsAppPage = l.Plan.PageConnID
	}
	return p
}
