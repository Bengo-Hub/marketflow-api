# Customers' Year in Review

A business sends each of its customers a link to their own year with it: how often they came, what they came back for, their busiest month. It is the customer side of the Year in Review that owners and staff see in POS, Ordering and the other apps (plan `year-recap-and-auto-break-bulk-2026-12-24`).

## Where the year comes from

MarketFlow owns the customer (the CRM contact), so it puts the year together. Nothing is stored.

- pos-api and ordering-backend each serve `GET /api/v1/{tenant}/s2s/recap/customer?crm_contact_id=&year=` behind the internal service key. Each answers with its part of the year (a `recap.Recap` of scope `customer`), or 204 when the contact has fewer visits than the tenant's `min_customer_visits` or the year is not open yet.
- `internal/modules/customerrecap` asks both at once and merges the parts with `recap.Merge`. A source without the route (404 or 405, an older deploy) is left out and named in `missing`. Any other failure fails the whole year, so a customer never gets half of it.
- The merged year is kept in Redis under `mf:customer-recap:v1:{tenant}:{contact}:{year}`: a day for a finished year, an hour for a running one or for a contact with nothing. Failures are never kept.

## The link

`/r/{token}` on marketflow-ui. The token is signed with the service's encryption key (`internal/platform/signedlink`, domain `marketflow/customer-recap/v1`) and carries the contact id and the year. It works until 1 April of the next year. The page reads `GET /api/v1/public/recap/{token}` (per-IP read limit, no sign-in):

- 200: the business (name, logo, brand colour from the tenant profile), the contact's first name and the year;
- 404 `invalid_link`: forged, expired, or the person was erased;
- 404 `no_recap`: nothing for the year;
- 502 `recap_unavailable`: a source did not answer; the page offers a retry.

The page is never indexed and sends no referrer.

Staff check a contact first with `GET /api/v1/contacts/{id}/year-in-review?year=` (the contacts permission and `customer_year_recap`). It returns the year as the link shows it, and the link itself.

## Sending

`POST /api/v1/{tenant}/campaigns/{campaign}/send-recap` (`customer_year_recap`, and the same acting-user rule as `send-sms`):

```json
{ "segment_id": "optional", "year": 2026, "channels": ["sms", "email"], "sms": "...", "email_subject": "...", "email_body": "..." }
```

- Sends open with the in-app launchers' season: 1 December to 31 January by default, set by the platform's `RECAP_DEFAULTS`. A year other than the season's is refused with 409 `not_open`.
- Every text must carry `{link}`. The default texts write the year in instead of `{year}`, because in January `{year}` is the new year.
- WhatsApp opens once Meta approves `broadcast_year_recap_v1` and `MF_CROSS_RECAP_WHATSAPP_TEMPLATE` names it. It is never a default channel: it sends the template (first name and the business), and the link goes on its "See your year" button (`buttons: ["link_path"]`), never in the text. Before that a WhatsApp send is refused with 409 `not_open`. Approval is per WhatsApp account, so a business with its own account syncs its templates under Settings > Providers > WhatsApp first.
- `GET /api/v1/campaigns/year-in-review` (`customer_year_recap`) tells the send dialog the season's year, whether sends are open, and the channels on offer.
- The send becomes a notifications-api broadcast (kind `marketing`) with the audience `{type: tenant_customers, recap_year, segment_id?}`. The engine pages `GET /api/v1/internal/contacts/reach?recap_year=`. There the reach decorator keeps only the contacts with a year to show, adds each one's `link`, and sets `recap_filter: true` so the engine knows the list was narrowed. The engine refuses a `recap_year` audience without that flag, and drops any recipient without a link.
- Consent, opt-outs, the STOP line, pacing, channel credits and the tenant's approval in notifications-ui Broadcasts are the engine's, as for every campaign send.

In marketflow-ui, Campaigns shows a season banner, "Send your customers their {year}". It makes a campaign named "Year in Review {year}" and opens the send. A manual SMS or email campaign has the same action.

## The business's combined year

`GET /api/v1/analytics/year-in-review?year=` (`year_recap`, which is on every plan, and the analytics permission, like the ROI figures) returns `{year, recap}`: the business's year from every source, merged into one recap. Each source's business recap is read from `GET /api/v1/{tenant}/s2s/recap/business?year=`, which is the same recap and Redis entry as the owner's page in that app, so nothing is computed twice.

- A source without the route (an older deploy) is named in `recap.missing` and the page is kept: 15 minutes for a running year, a day for a finished one.
- A source that fails is also named in `recap.missing`, but that answer is not kept, so the next read asks again. When no source answers, the call fails with 502 `recap_unavailable`.
- `recap` is null when no source has anything for the year yet.

In marketflow-ui it is the "Your year" page under Analytics, with the season banner on the dashboard.

## Config

| Setting | Used for |
|---|---|
| `MF_SECURITY_ENCRYPTION_KEY` | signs the links; without it no link is made and sends are refused (409) |
| `MF_CROSS_POS_URL`, `MF_CROSS_ORDERING_URL` | the two sources |
| `MF_CROSS_INTERNAL_SERVICE_KEY` | the S2S calls |
| `MF_CROSS_PORTAL_URL` | the host the links point at (it must stay `https://marketflow.codevertexafrica.com` for the WhatsApp button) |
| `MF_CROSS_RECAP_WHATSAPP_TEMPLATE` | the approved WhatsApp template (`broadcast_year_recap_v1`); empty keeps WhatsApp off |
| `RECAP_DEFAULTS` | the season (shared with every service's recap) |
