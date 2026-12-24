package tenantmerge

import (
	"context"

	eventslib "github.com/Bengo-Hub/shared-events"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// move re-keys one table's S rows to T. $1 is S, $2 is T, $3 the outlet id and $4 S's slug.
type move struct {
	table string
	sql   string
	// plain: the statement takes only $1 and $2 (the table has no metadata to stamp).
	plain bool
	// left counts S rows that stay because T already holds the same key; empty when none can.
	left string
}

// stamp adds the outlet and the source business to a row's metadata.
const stamp = `COALESCE(metadata, '{}'::jsonb) || jsonb_build_object('outlet_id', $3::text, 'merged_from', $4::text)`

func rekeyStamped(table string) move {
	return move{table: table, sql: `UPDATE ` + table + ` SET tenant_id = $2, metadata = ` + stamp + ` WHERE tenant_id = $1`}
}

// always moves with every merge. Contacts follow accounts (see handleTx).
var always = []move{rekeyStamped("accounts")}

// withHistory moves only when the owner ticked history for marketflow. A testimonial T already
// holds (the same fingerprint) stays on S.
var withHistory = []move{
	rekeyStamped("campaigns"),
	rekeyStamped("leads"),
	rekeyStamped("activities"),
	rekeyStamped("chat_sessions"),
	rekeyStamped("scheduled_meetings"),
	rekeyStamped("profile_events"),
	{table: "tasks", sql: `UPDATE tasks SET tenant_id = $2 WHERE tenant_id = $1`, plain: true},
	{
		table: "testimonials",
		sql: `UPDATE testimonials s SET tenant_id = $2, metadata = ` + stamp + ` WHERE s.tenant_id = $1
			AND NOT EXISTS (SELECT 1 FROM testimonials t WHERE t.tenant_id = $2 AND t.fingerprint = s.fingerprint)`,
		left: `SELECT count(*) FROM testimonials WHERE tenant_id = $1`,
	},
}

func moves(history bool) []move {
	if !history {
		return always
	}
	return append(append([]move{}, always...), withHistory...)
}

func (m move) run(ctx context.Context, tx *ent.Tx, req eventslib.TenantMergeRequest) (moved, left int, err error) {
	args := []any{req.SourceID, req.TargetID, req.HQOutletID.String(), req.SourceSlug}
	if m.plain {
		args = args[:2]
	}
	r, err := tx.ExecContext(ctx, m.sql, args...)
	if err != nil {
		return 0, 0, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return 0, 0, err
	}
	if m.left != "" {
		if left, err = count(ctx, tx, m.left, req.SourceID); err != nil {
			return 0, 0, err
		}
	}
	return int(n), left, nil
}
