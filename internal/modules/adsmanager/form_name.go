package adsmanager

// formName is the instant form's name. Meta refuses a name any form on the Page already has,
// archived forms included, so a boost relaunched under the same name failed at the creative step
// (2026-12-08). The tail of this boost's Meta campaign id makes the name unique and stays the
// same across retries of the same boost.
func formName(boost, metaCampaignID string) string {
	tail := metaCampaignID
	if len(tail) > 6 {
		tail = tail[len(tail)-6:]
	}
	if tail == "" {
		return boost + " form"
	}
	return boost + " form " + tail
}
