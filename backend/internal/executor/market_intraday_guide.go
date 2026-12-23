package executor

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"hi-stock/backend/internal/storage"
)

// Do not extract breadth from model prose: the two counts must be from the
// same, authenticated snapshot and available by the prior publication.
type priorBreadth struct {
	At      time.Time `json:"bar_time"`
	Rising  *int      `json:"rising"`
	Falling *int      `json:"falling"`
}

func readPriorBreadth(ctx context.Context, s *storage.Store, p marketPrior, day string) *priorBreadth {
	var raw, digest string
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT p.payload_json,p.payload_sha256 FROM analysis_snapshot a JOIN analysis_snapshot_part p ON p.snapshot_id=a.id WHERE a.run_id=? AND a.domain='market' AND p.part_key='market_facts'`, p.RunID).Scan(&raw, &digest); err != nil || digest != fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) {
		return nil
	}
	var snap struct {
		Day     string       `json:"trade_date"`
		AsOf    time.Time    `json:"as_of"`
		Breadth priorBreadth `json:"breadth"`
	}
	if json.Unmarshal([]byte(raw), &snap) != nil || snap.Day != day || !snap.AsOf.Equal(p.AnalysisAt) {
		return nil
	}
	b := snap.Breadth
	if b.At.In(marketTZ).Format(time.DateOnly) != day || b.At.After(p.PublishedAt) || b.Rising == nil || b.Falling == nil || *b.Rising < 0 || *b.Falling < 0 {
		return nil
	}
	return &b
}

const intradayJudgementGuide = `仅推演本日剩余时段，不将盘中价写作收盘价。按你认为最重要的分歧组织，不必逐项复述。若有早盘、盘前或最近版本，挑出影响决策的原假设：新证据支持、推翻还是尚不能验证？不必为了变化而改判。
日内近端低点可以只是观察线。若再破低，区分短暂刺破收回与反抽失败，尽可能估计后者还有多大下探空间、哪些证据会让你撤回判断。可参考历史结构、同段波动，也可提出更合适的依据；缺乏承接证据就说未确认，不为填数硬找支撑。区分盘中风险和最终收盘，解释值得注意的分歧，例如方向转弱但预测区间收窄。反过来若市场转强，说明怎样验证，而非预设看空。`

const remainingGuide = ` remaining_stats 是可选参照，不是预测或指令。历史完整8段交易日，slot_shanghai 为今日最近完整30分钟段末，base_close 是该段收价，未必等于最新报价。all 为同段全样本；similar 只匹配“截至该段最高价高于开盘且回吐至少一半上冲幅度”是否成立及累计成交额较上一开市日同段增减方向，未匹配市场广度或消息。n 是各组样本数；low_pct、high_pct、close_pct 是其后最低、最高、收盘相对该段收价的百分比[P25,P50,P75]，low_p10_pct 为更深尾部而非最坏界限；break_low_n 为其后跌破截至该段最低的次数，break_low_median_pct 仅指这些破低样本的下探中位数。换算参考点位用 base_close×(1+百分数/100)，注意段末以来已经发生的波动。历史频率不是情景概率；小样本、行情偏离段末或制度差异可降低权重或不用。若引用报基准和样本量，ref 只放引用字段。structure 为历史完整分时合成的局部拐点候选，不代表当前有效；仅核实的历史端点可列 levels 并引用对应 ref，统计换算的点位只作风险估计。`

// A pivot needs two complete open days on either side. Return evidence,
// not a support verdict: the model can reject previously broken levels.
func remainingStructure(code string, price float64, days []remainingDay) []marketBar {
	var lows, highs []remainingDay
	for i := 2; i+2 < len(days); i++ {
		d := days[i]
		if days[i-2].Age-days[i+2].Age != 4 {
			continue
		}
		low, high := d.Low < price, d.High > price
		for j := i - 2; j <= i+2; j++ {
			if i != j {
				low = low && d.Low < days[j].Low
				high = high && d.High > days[j].High
			}
		}
		if low {
			lows = append(lows, d)
		}
		if high {
			highs = append(highs, d)
		}
	}
	slices.SortFunc(lows, func(a, b remainingDay) int { return cmp.Or(cmp.Compare(b.Low, a.Low), cmp.Compare(a.Age, b.Age)) })
	slices.SortFunc(highs, func(a, b remainingDay) int { return cmp.Or(cmp.Compare(a.High, b.High), cmp.Compare(a.Age, b.Age)) })
	var out []marketBar
	for _, d := range slices.Concat(lows[:min(3, len(lows))], highs[:min(2, len(highs))]) {
		if slices.ContainsFunc(out, func(b marketBar) bool { return b.Date == d.Date }) {
			continue
		}
		day, err := time.ParseInLocation(time.DateOnly, d.Date, marketTZ)
		if err != nil {
			continue
		}
		out = append(out, marketBar{Code: code, Date: d.Date, At: day.Add(15 * time.Hour), Freq: "8x30m", Open: &d.Open, Low: &d.Low, High: &d.High, Close: d.Close, Ref: "intraday_pivot:" + code + ":" + d.Date})
	}
	return out
}
