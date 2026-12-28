package research

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// The model selects a hypothesis, not its horizon, evidence scope or result.
type Forecast struct {
	Code      string  `json:"code"`
	Benchmark string  `json:"benchmark"`
	Direction string  `json:"direction"`
	Threshold float64 `json:"threshold"`
	Handle    string  `json:"handle"`
}

func (s *Session) Submit(sh *Shadow, f Finding) error {
	if sh.Scope != s.scope {
		return errors.New("INVALID_SCOPE")
	}
	if h := f.Hypothesis; h != nil {
		if _, err := sh.hypothesisSource(h); err != nil {
			return err
		}
		var match bool
		err := s.store.OLTP.Reader.QueryRow(`SELECT EXISTS(SELECT 1 FROM research_claim WHERE claim_id=? AND domain='market' AND json_extract(body,'$.agent_version_id')=? AND json_extract(body,'$.model_id')=?)`, sh.Recalled[h.Code].Anchor, sh.AgentVersion, sh.ModelID).Scan(&match)
		if err != nil || !match {
			return errors.New("SUBMISSION_REJECTED: 锚点角色或模型不同，请将 hypothesis 设为 null")
		}
	}
	if p := f.Forecast; p != nil {
		for _, e := range s.entries {
			if e.Cohort != nil {
				return errors.New("SUBMISSION_REJECTED: 固定成分截面仅作事后观察，请将 forecast 设为 null")
			}
		}
		if s.scope.Grant != TrendGrant {
			return errors.New("SUBMISSION_REJECTED: 本派别只提交观察，不登记趋势预测")
		}
		if sh.ForDate == "" || !slices.Contains(f.Handles, p.Handle) || p.Direction != "outperform" && p.Direction != "underperform" || p.Threshold < 0 || p.Threshold > 100 || math.IsNaN(p.Threshold) || !barCode.MatchString(p.Code) || !barCode.MatchString(p.Benchmark) || p.Code == p.Benchmark {
			return errors.New("SUBMISSION_REJECTED: 预测需有效个股、指数、方向及非负百分点阈值；无证据请填 null")
		}
		e, ok := s.entries[p.Handle]
		if !ok || e.Analysis == nil {
			return errors.New("SUBMISSION_REJECTED: 预测需引用含 code 的计算结果")
		}
		t, err := load(s.store, e)
		if err != nil {
			return err
		}
		i := slices.Index(t.Columns, "code")
		if i < 0 || !slices.ContainsFunc(t.Rows, func(row []any) bool { return row[i] == p.Code }) {
			return errors.New("SUBMISSION_REJECTED: 计算结果 code 列没有所选个股")
		}
		day := s.scope.At.In(barZone).Format(time.DateOnly)
		stock, index := false, false
		for _, v := range s.entries {
			r := v.Request
			if r == nil || r.Dataset != "daily_bars" {
				continue
			}
			want := ""
			if r.Kind == "stock" && r.Adjustment == "forward" {
				want = p.Code
			} else if r.Kind == "index" && r.Adjustment == "none" {
				want = p.Benchmark
			} else {
				continue
			}
			table, err := load(s.store, v)
			if err != nil {
				return err
			}
			for _, row := range table.Rows {
				if row[0] == want && row[2] == day {
					if r.Kind == "stock" {
						stock = true
					} else {
						index = true
					}
					break
				}
			}
			if stock && index {
				break
			}
		}
		if !stock || !index {
			return errors.New("SUBMISSION_REJECTED: 需本轮个股前复权及指数不复权当日日线，无法核实可不预测")
		}
	}
	template := f.Conclusion
	rendered, err := bindCells(s.store, sh, f)
	if err != nil {
		return err
	}
	f.Conclusion = rendered
	if err := sh.Accept(f); err != nil {
		return err
	}
	sh.Template = template
	return nil
}

func (s *Shadow) registerForecast(ctx context.Context, tx *sql.Tx, at time.Time) error {
	f := s.Finding.Forecast
	claim := TrendClaim{Code: f.Code, Benchmark: f.Benchmark, Direction: f.Direction, Threshold: f.Threshold, PublishedAt: at, Day: s.Scope.At.In(barZone).Format(time.DateOnly), ForDate: s.ForDate}
	if claim.Validate() != nil || at.Before(s.Scope.At) {
		return errors.New("CLAIM_WINDOW_INVALID")
	}
	data, err := json.Marshal(claim)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO research_claim(claim_id,run_id,domain,for_date,published_at,body) VALUES(?,?,'trend_shadow',?,?,?)`, fmt.Sprintf("trend:%d", s.Scope.RunID), s.Scope.RunID, s.ForDate, at.Format(time.RFC3339Nano), string(data))
	return err
}
