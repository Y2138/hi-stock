package research

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"

	"hi-stock/backend/internal/storage"
)

// Anonymous point comparison only. Sorting by value hides the source without
// storing a mapping or allowing repeated requests to reshuffle the exercise.
// Exclude event dates, report text, identities, costs and realized labels.
type BlindPanel struct {
	Protocol    string      `json:"protocol"`
	PriorClock  string      `json:"prior_clock"`
	Clock       string      `json:"clock"`
	PriorPoint  float64     `json:"prior_point_pct"`
	Moves       []BlindMove `json:"moves"`
	Forecasts   []float64   `json:"forecasts_pct"`
	Fingerprint string      `json:"fingerprint"`
	Independent bool        `json:"independent_models"`
	Release     bool        `json:"production_authorized"`
}
type BlindMove struct {
	Code   string  `json:"code"`
	Before float64 `json:"before_pct"`
	After  float64 `json:"after_pct"`
}

var ErrBlindPanel = errors.New("缺少可核的独立盘中重判与原始预测")

func IntradayPanel(ctx context.Context, s *storage.Store, id int64) (BlindPanel, error) {
	var empty BlindPanel
	var stamp, day, raw string
	err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT finished_at,target_date,run_snapshot FROM job_run WHERE id=? AND scope_key='market_shadow' AND session_phase='intraday' AND attempt_count=1 AND trigger_kind='manual' AND formal=0 AND side_effect_policy='none' AND status='success'`, id).Scan(&stamp, &day, &raw)
	if err != nil {
		return empty, ErrBlindPanel
	}
	var snap struct {
		Source int64 `json:"source_run,string"`
	}
	body, err := s.Blobs.Resolve(raw)
	if err != nil || json.Unmarshal([]byte(body), &snap) != nil || snap.Source <= 0 {
		return empty, ErrBlindPanel
	}
	finished, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || finished.After(time.Now()) || !finished.Before(marketDay(day).Add(15*time.Hour)) {
		return empty, ErrBlindPanel
	}
	sh, err := LoadShadow(ctx, s, id)
	if err != nil || sh.Reassessment == nil || sh.Reassessment.Historical || sh.Finding == nil || sh.checkRevision(*sh.Finding) != nil {
		return empty, ErrBlindPanel
	}
	pair, input, err := ReassessmentInputs(ctx, s, snap.Source, finished)
	if err != nil || pair.Day != day || pair.Prior != sh.Reassessment.Prior || pair.Source != sh.Reassessment.Source || !pair.Anchor.Equal(sh.Reassessment.Anchor) || !pair.PriorAnchor.Equal(sh.Reassessment.PriorAnchor) || !pair.Cutoff.Equal(sh.Scope.At) || !pair.Cutoff.Equal(sh.Reassessment.Cutoff) || pair.ModelID != sh.ModelID || pair.AgentVersion != sh.AgentVersion {
		return empty, ErrBlindPanel
	}
	e, ok := sh.Evidence[sh.Reassessment.Handle]
	frozen, err := json.Marshal(input)
	if !ok || err != nil || e.Scope != sh.Scope || e.Analysis != nil || storage.BlobPrefix+digest(frozen) != e.Blob {
		return empty, ErrBlindPanel
	}
	if _, err := load(s, e); err != nil {
		return empty, ErrBlindPanel
	}
	// Read only the original sealed point. IntradayReview would load later bars.
	src, err := readSlice(ctx, s, snap.Source, true)
	if err != nil {
		return empty, ErrBlindPanel
	}
	code := "000001.SH"
	original, ok := src.Points[code]
	if !ok || math.Abs(original) > 100 || pair.Baseline[code] != sh.Reassessment.Baseline[code] {
		return empty, ErrBlindPanel
	}
	p := BlindPanel{Protocol: "point_only.v1", PriorClock: pair.PriorAnchor.In(barZone).Format("15:04:05"), Clock: pair.Anchor.In(barZone).Format("15:04:05"), PriorPoint: pair.Baseline[code], Forecasts: []float64{original, *sh.Finding.Revision.Point}}
	slices.Sort(p.Forecasts)
	for _, row := range input.Rows {
		prev := row[1].(float64)
		pct := func(v any) float64 { return math.Round((v.(float64)/prev-1)*100000) / 1000 }
		p.Moves = append(p.Moves, BlindMove{row[0].(string), pct(row[2]), pct(row[3])})
	}
	sealed, err := json.Marshal(p)
	if err != nil {
		return empty, ErrBlindPanel
	}
	p.Fingerprint = digest(sealed)
	return p, nil
}
