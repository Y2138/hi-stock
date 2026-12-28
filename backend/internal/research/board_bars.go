package research

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Reuse the exact code allowlist in the existing projection. This is a
// present-cohort retrospective, never a historical constituent backtest.
func (s *Session) BoardBars(ctx context.Context, kind, board string, days int) (Preview, error) {
	if !slices.Contains([]string{TrendGrant, ChipGrant, RelayGrant}, s.scope.Grant) || !barCode.MatchString(board) || days < 1 || days > 60 || kind != "industry" && kind != "concept" {
		return Preview{}, errors.New("INVALID_SCOPE")
	}
	start := time.Now()
	ctx, release, err := s.reserve(ctx)
	if err != nil {
		return Preview{}, err
	}
	defer release()
	var m Membership
	if kind == "industry" {
		m, err = IndustrySnapshot(ctx, s.store, board, s.scope.At.In(barZone).Format(time.DateOnly), s.scope.At)
	} else {
		m, err = ConceptSnapshot(ctx, s.store, board, s.scope.At)
	}
	if err != nil {
		return Preview{}, errors.New("MEMBER_READ_FAILED")
	}
	if m.Status != "last_observed" || len(m.Members) == 0 || m.Expected != len(m.Members) || m.Version == "" || m.Available.After(s.scope.At) {
		return Preview{}, errors.New("NO_VERIFIED_MEMBERS: 成分批次、身份或数量不可核，不可用全市场代替")
	}
	req := BarRequest{Dataset: "daily_bars", Kind: "stock", Channel: "hithink", Adjustment: "forward", Codes: m.Members, Days: days}
	p, err := ProjectBars(ctx, s.store.OLAP.DB, s.scope.At, req)
	if err != nil {
		return Preview{}, errors.New("PROJECTION_FAILED: 行情不可用或超出预算，请缩小窗口")
	}
	if len(p.Table.Rows) == 0 {
		return Preview{}, errors.New("NO_MEMBER_BARS: 可核成员没有可见行情")
	}
	s.scanned += len(p.Table.Rows) + m.Expected
	if s.scanned > 300000 {
		return Preview{}, errBudget
	}
	t := p.Table
	p.Table = Table{}
	p.Status = "partial"
	p.Gaps = append(p.Gaps, fmt.Sprintf("%s %s 使用截至委托时可核的 %s 成分截面，共 %d 只，按该固定名单事后观察。不可视为各历史日的真实成员，不得宣称无幸存者偏差、全行业最优或进行历史盲测。", kind, board, m.Effective, m.Expected))
	if available, err := time.Parse(time.RFC3339Nano, p.AvailableAt); err != nil || m.Available.After(available) {
		p.AvailableAt = m.Available.UTC().Format(time.RFC3339Nano)
	}
	m.Members = nil
	raw, _ := json.Marshal([]any{"fixed-cohort.v1", kind, m, p.DataVersion})
	p.DataVersion = digest(raw)
	return s.save(ctx, Evidence{Request: &req, Projection: &p, Cohort: &m}, t, start)
}
