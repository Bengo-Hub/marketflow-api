package presence

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
)

// The drift check and the push (Yext and Uberall do the same for listings): read the platform,
// list what differs from the presence profile, push only what the owner chose (or, with automatic
// sync allowed, every difference), then read the platform again to confirm the change landed.
// The last result per place is kept in tenant metadata presence_drift, so the page shows it
// without calling any platform.

// MetaDrift is the tenant metadata key of the drift results.
const MetaDrift = "presence_drift"

// PushRecord is the last push to a place.
type PushRecord struct {
	At          time.Time `json:"at"`
	By          string    `json:"by"`
	Fields      []string  `json:"fields"`
	Confirmed   bool      `json:"confirmed"`
	Unconfirmed []string  `json:"unconfirmed,omitempty"`
	Error       string    `json:"error,omitempty"`
}

// Record is the last check of one place.
type Record struct {
	Platform  string      `json:"platform"`
	Name      string      `json:"name"`
	CheckedAt time.Time   `json:"checked_at"`
	Diffs     []Diff      `json:"diffs"`
	Error     string      `json:"error,omitempty"`
	Waiting   bool        `json:"waiting,omitempty"` // Google has not approved Business Profile access yet
	Push      *PushRecord `json:"push,omitempty"`
	// Landed is, by field, our value the platform was last seen showing.
	Landed map[string]string `json:"landed,omitempty"`
}

// compare fills the record's differences from what the platform shows and remembers the values
// that landed.
func (rec *Record) compare(want Desired, have map[string]string) {
	rec.Diffs = Differences(want, have)
	differs := map[string]bool{}
	for i, d := range rec.Diffs {
		differs[d.Field] = true
		rec.Diffs[i].ChangedThere = rec.Landed[d.Field] != "" && rec.Landed[d.Field] == want.Values[d.Field]
	}
	for k, v := range want.Values {
		if v == "" || differs[k] {
			continue
		}
		if rec.Landed == nil {
			rec.Landed = map[string]string{}
		}
		rec.Landed[k] = v
	}
}

// autoFields are the differences automatic sync may push. Google's API policy forbids undoing its
// edits automatically, so on a Business Profile a field changed there waits for a person.
func (rec Record) autoFields() []string {
	out := []string{}
	for _, d := range rec.Diffs {
		if rec.Platform == BusinessProfile && d.ChangedThere {
			continue
		}
		out = append(out, d.Field)
	}
	return out
}

// Errors.
var (
	ErrNoTarget  = errors.New("that account is not connected")
	ErrGuideOnly = errors.New("this platform's API cannot change a profile; paste the text in its app")
)

// counter counts platform calls for the worker's budget.
type counter struct{ n int }

func (c *counter) add() {
	if c != nil {
		c.n++
	}
}

func (s *Service) target(ctx context.Context, tid uuid.UUID, key string) (Target, error) {
	ts, err := s.Targets(ctx, tid)
	if err != nil {
		return Target{}, err
	}
	for _, t := range ts {
		if t.Key == key {
			return t, nil
		}
	}
	return Target{}, ErrNoTarget
}

// read reads a place with the bounded retry.
func (s *Service) read(ctx context.Context, tid uuid.UUID, tg Target, r Remote, c *counter) (map[string]string, error) {
	var have map[string]string
	err := withRetry(ctx, s.Sleep, func() error {
		c.add()
		var err error
		have, err = r.Read(ctx, tid, tg)
		return err
	})
	return have, err
}

// Check reads one place now and records what differs.
func (s *Service) Check(ctx context.Context, tid uuid.UUID, key string) (Record, error) {
	return s.check(ctx, tid, key, nil)
}

func (s *Service) check(ctx context.Context, tid uuid.UUID, key string, c *counter) (Record, error) {
	_, p, err := s.Profile(ctx, tid)
	if err != nil {
		return Record{}, err
	}
	tg, err := s.target(ctx, tid, key)
	if err != nil {
		return Record{}, err
	}
	r := s.remote(tg.Platform)
	if r == nil {
		return Record{}, ErrGuideOnly
	}
	rec := s.previous(ctx, tid, key)
	rec.Platform, rec.Name, rec.CheckedAt, rec.Error, rec.Waiting = tg.Platform, tg.Name, s.now().UTC(), "", false
	have, err := s.read(ctx, tid, tg, r, c)
	if err != nil {
		rec.Diffs, rec.Error, rec.Waiting = []Diff{}, plainError(err), notApproved(err)
	} else {
		rec.compare(Want(tg.Platform, p), have)
	}
	return rec, s.save(ctx, tid, key, rec)
}

// Push writes the chosen fields to one place (every difference when fields is empty), then reads
// it back to confirm. by is who asked ("user:{id}" or "autosync").
func (s *Service) Push(ctx context.Context, tid uuid.UUID, key string, fields []string, by string) (Record, error) {
	return s.push(ctx, tid, key, fields, by, nil)
}

func (s *Service) push(ctx context.Context, tid uuid.UUID, key string, fields []string, by string, c *counter) (Record, error) {
	_, p, err := s.Profile(ctx, tid)
	if err != nil {
		return Record{}, err
	}
	tg, err := s.target(ctx, tid, key)
	if err != nil {
		return Record{}, err
	}
	r := s.remote(tg.Platform)
	if r == nil {
		return Record{}, ErrGuideOnly
	}
	want := Want(tg.Platform, p)
	rec := s.previous(ctx, tid, key)
	rec.Platform, rec.Name = tg.Platform, tg.Name
	have, err := s.read(ctx, tid, tg, r, c)
	if err != nil {
		rec.CheckedAt, rec.Error, rec.Waiting = s.now().UTC(), plainError(err), notApproved(err)
		return rec, errors.Join(s.save(ctx, tid, key, rec), err)
	}
	var pick []string
	for _, d := range Differences(want, have) {
		if len(fields) == 0 || slices.Contains(fields, d.Field) {
			pick = append(pick, d.Field)
		}
	}
	rec.CheckedAt, rec.Error, rec.Waiting = s.now().UTC(), "", false
	if len(pick) == 0 {
		rec.compare(want, have)
		return rec, s.save(ctx, tid, key, rec)
	}
	pr := &PushRecord{At: s.now().UTC(), By: by, Fields: pick}
	rec.Push = pr
	werr := withRetry(ctx, s.Sleep, func() error { c.add(); return r.Write(ctx, tid, tg, want, pick) })
	if werr != nil {
		pr.Error = plainError(werr)
		rec.compare(want, have)
		return rec, errors.Join(s.save(ctx, tid, key, rec), werr)
	}
	// Read back: a field still different did not land (the platform may refuse it quietly).
	if after, err := s.read(ctx, tid, tg, r, c); err != nil {
		pr.Error = "pushed, but the read back failed: " + plainError(err)
		pr.Unconfirmed = pick
	} else {
		rec.compare(want, after)
		for _, d := range rec.Diffs {
			if slices.Contains(pick, d.Field) {
				pr.Unconfirmed = append(pr.Unconfirmed, d.Field)
			}
		}
		pr.Confirmed = len(pr.Unconfirmed) == 0
	}
	return rec, s.save(ctx, tid, key, rec)
}

// Records are the last results by place.
func Records(t *ent.Tenant) map[string]Record {
	out := map[string]Record{}
	raw, ok := t.Metadata[MetaDrift].(map[string]any)
	if !ok {
		return out
	}
	for k, v := range raw {
		var r Record
		if remarshal(v, &r) == nil {
			out[k] = r
		}
	}
	return out
}

func (s *Service) previous(ctx context.Context, tid uuid.UUID, key string) Record {
	t, err := s.DB.Tenant.Get(ctx, tid)
	if err != nil {
		return Record{Diffs: []Diff{}}
	}
	if r, ok := Records(t)[key]; ok {
		return r
	}
	return Record{Diffs: []Diff{}}
}

// save writes one place's record, keeping the others.
func (s *Service) save(ctx context.Context, tid uuid.UUID, key string, rec Record) error {
	t, err := s.DB.Tenant.Get(ctx, tid)
	if err != nil {
		return err
	}
	all := Records(t)
	all[key] = rec
	return metastore.SetKeys(ctx, s.DB, tid, map[string]any{MetaDrift: all})
}

func notApproved(err error) bool {
	var oe *OrderingError
	return errors.As(err, &oe) && oe.Code == CodeNotApproved
}

// plainError is the reason a person reads.
func plainError(err error) string {
	var oe *OrderingError
	if errors.As(err, &oe) {
		switch oe.Code {
		case CodeNotApproved:
			return "waiting for Google to approve Business Profile access"
		case "not_connected", "no_location", "reconnect":
			return "connect the Business Profile in ordering and pick the location"
		}
	}
	msg := err.Error()
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return msg
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
