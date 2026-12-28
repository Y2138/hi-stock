package research

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

// A new question on old evidence gets a new run, new handles and a fresh
// model context. No old SQL, result, case outcome or conversation crosses.
type FrozenOrigin struct {
	RunID       int64     `json:"run_id"`
	Cutoff      time.Time `json:"cutoff"`
	InputDigest string    `json:"input_digest"`
	InputCount  int       `json:"input_count"`
}

var ErrFrozenSource = errors.New("原号不具备同范围、同版本的完整冻结输入")

func verifyFrozenCohort(s *Session, e Evidence, t Table) error {
	m, r := e.Cohort, e.Request
	if m == nil {
		return nil
	}
	if s.scope.Grant == MarketGrant || r.Dataset != "daily_bars" || r.Kind != "stock" || r.Channel != "hithink" || r.Adjustment != "forward" || m.Status != "last_observed" || m.Batch <= 0 || m.Revision < 0 || m.Version == "" {
		return ErrFrozenSource
	}
	if !barCode.MatchString(m.Board) || marketDay(m.Day).IsZero() || !m.Cutoff.Equal(s.scope.At) || m.Cutoff.In(barZone).Format(time.DateOnly) != m.Day || marketDay(m.Effective).IsZero() || m.Effective > m.Day || m.Available.IsZero() || m.Available.After(m.Cutoff) || m.Expected < 1 || m.Expected > 6000 || len(r.Codes) != m.Expected || r.Codes != nil && len(r.Codes) == 0 {
		return ErrFrozenSource
	}
	at, err := time.Parse(time.RFC3339Nano, e.Projection.AvailableAt)
	if err != nil || m.Available.After(at.UTC()) {
		return ErrFrozenSource
	}
	raw, err := json.Marshal([]any{"industry.snapshot.v1", m.Board, m.Batch, m.Effective, r.Codes})
	if err != nil || !slices.IsSorted(r.Codes) || m.Revision == 0 && m.Version != digest(raw) || m.Revision > 0 && m.Version != digest([]byte(strings.Join(r.Codes, "\n"))) {
		return ErrFrozenSource
	}
	allowed := make(map[string]bool, len(r.Codes))
	for _, code := range r.Codes {
		if allowed[code] || !disclosureStock.MatchString(code) {
			return ErrFrozenSource
		}
		allowed[code] = true
	}
	if len(t.Columns) != 15 || len(t.Types) != len(t.Columns) || len(t.Rows) != e.Rows || len(t.Rows) > 60000 {
		return ErrFrozenSource
	}
	for i, col := range []string{"code", "kind", "bar_date", "bar_time", "channel", "adjustment", "open", "high", "low", "close", "prev_close", "volume", "volume_unit", "turnover", "available_at"} {
		if t.Columns[i] != col || t.Types[i] != []string{"VARCHAR", "VARCHAR", "VARCHAR", "VARCHAR", "VARCHAR", "VARCHAR", "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE", "VARCHAR", "DOUBLE", "VARCHAR"}[i] {
			return ErrFrozenSource
		}
	}
	seen := map[[2]string]bool{}
	for _, row := range t.Rows {
		if len(row) != len(t.Columns) {
			return ErrFrozenSource
		}
		code, _ := row[0].(string)
		day, _ := row[2].(string)
		barTime, _ := row[3].(string)
		known, _ := row[14].(string)
		key := [2]string{code, day}
		if !allowed[code] || seen[key] || row[1] != r.Kind || row[4] != r.Channel || row[5] != r.Adjustment || !slices.Contains(e.Projection.Coverage.OpenDays, day) {
			return ErrFrozenSource
		}
		bar, err := time.Parse(time.RFC3339Nano, barTime)
		if err != nil || !bar.Equal(marketDay(day).Add(15*time.Hour)) {
			return ErrFrozenSource
		}
		stamp, err := time.Parse(time.RFC3339Nano, known)
		if err != nil || stamp.Before(bar) || stamp.After(at) {
			return ErrFrozenSource
		}
		seen[key] = true
	}
	return nil
}

func FrozenSource(ctx context.Context, store *storage.Store, id int64, mode string) (Shadow, error) {
	s, err := LoadShadow(ctx, store, id)
	if err != nil || s.Scope.Mode() != mode || s.Scope.At.IsZero() || s.Scope.At.After(time.Now()) || s.Origin != nil || s.Reassessment != nil || s.Finding == nil || len(s.Recalled) > 0 {
		return Shadow{}, ErrFrozenSource
	}
	var ok bool
	if err := store.OLTP.Reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_run WHERE id=? AND status='success' AND attempt_count=1 AND trigger_kind='manual' AND session_phase='postclose' AND scope_key=? AND side_effect_policy='none' AND formal=0)`, id, mode).Scan(&ok); err != nil || !ok {
		return Shadow{}, ErrFrozenSource
	}
	return s, nil
}

func (s *Session) SeedFrozen(ctx context.Context, sh *Shadow, source Shadow) ([]Preview, error) {
	a, b := sh.Scope, source.Scope
	if a != s.scope || a.RunID == b.RunID || a.Branch != b.Branch || a.Grant != b.Grant || !a.At.Equal(b.At) || sh.AgentVersion != source.AgentVersion || sh.ModelID != source.ModelID || len(s.entries) > 0 || source.Origin != nil || source.Reassessment != nil || len(source.Recalled) > 0 {
		return nil, ErrFrozenSource
	}
	keys := []string{}
	for h, e := range source.Evidence {
		if e.Request != nil {
			keys = append(keys, h)
		}
	}
	slices.Sort(keys)
	if len(keys) == 0 || len(keys) > 8 {
		return nil, ErrFrozenSource
	}
	fingerprint := []any{CatalogVersion, b.Grant, b.Branch, b.At, source.AgentVersion, source.ModelID}
	previews := []Preview{}
	for _, h := range keys {
		start := time.Now()
		e := source.Evidence[h]
		r := e.Request
		if e.Scope != b || e.Handle != h || e.Catalog != CatalogVersion || e.Analysis != nil || e.Projection == nil || e.Projection.DataVersion == "" || e.Rows < 1 || e.Rows > 60000 {
			return nil, ErrFrozenSource
		}
		if r.Dataset == "limit_events" {
			if b.Grant != RelayGrant {
				return nil, ErrFrozenSource
			}
		} else if r.validate() != nil || b.Grant == MarketGrant && (r.Kind != "index" || r.Adjustment != "none") {
			return nil, ErrFrozenSource
		}
		at, err := time.Parse(time.RFC3339Nano, e.Projection.AsOf)
		if err != nil || !at.Equal(b.At) {
			return nil, ErrFrozenSource
		}
		available, err := time.Parse(time.RFC3339Nano, e.Projection.AvailableAt)
		if err != nil || available.After(at) {
			return nil, ErrFrozenSource
		}
		s.scanned += e.Rows
		s.calls++
		if s.scanned > 300000 {
			return nil, errBudget
		}
		t, err := load(s.store, e)
		if err != nil {
			return nil, err
		}
		if verifyFrozenCohort(s, e, t) != nil {
			return nil, ErrFrozenSource
		}
		p, err := s.save(ctx, Evidence{Request: r, Projection: e.Projection, Cohort: e.Cohort}, t, start)
		if err != nil {
			return nil, err
		}
		fingerprint = append(fingerprint, []any{e.Blob, r, e.Projection.DataVersion})
		previews = append(previews, p)
	}
	data, err := json.Marshal(fingerprint)
	if err != nil {
		return nil, err
	}
	sh.Origin = &FrozenOrigin{RunID: b.RunID, Cutoff: b.At, InputDigest: digest(data), InputCount: len(keys)}
	sh.ForDate = source.ForDate
	return previews, nil
}
