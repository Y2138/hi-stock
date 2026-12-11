package datasource

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
)

type CorporateAction struct {
	ExDate                                    string
	Dividend, Bonus, RightsRatio, RightsPrice *float64
	RawSummary                                string
}

// FetchCorporateActions preserves source dates and does not invent missing monetary fields.
func (c *HithinkClient) FetchCorporateActions(ctx context.Context, code, from, to string) ([]CorporateAction, error) {
	raw, err := c.Get(ctx, "/api/a-share/corporate-actions/adjustment-factors", map[string]string{"thscode": code, "from": from, "to": to})
	if err != nil {
		return nil, err
	}
	var env struct {
		Item []map[string]any `json:"item"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	if env.Item == nil {
		return nil, fmt.Errorf("公司行动缺少 item")
	}
	out := make([]CorporateAction, 0, len(env.Item))
	seen := map[string]bool{}
	for _, row := range env.Item {
		ms, ok := anyFloat(row["ex_date_ms"])
		if !ok || ms <= 0 {
			return nil, fmt.Errorf("公司行动缺少 ex_date_ms")
		}
		date := msToShanghaiDate(int64(ms))
		if date < from || date > to || seen[date] {
			return nil, fmt.Errorf("公司行动日期超范围或重复: %s", date)
		}
		seen[date] = true
		ptr := func(k string) *float64 {
			if v, ok := anyFloat(row[k]); ok {
				return &v
			}
			return nil
		}
		summary, _ := json.Marshal(row)
		out = append(out, CorporateAction{date, ptr("dividend_per_share"), ptr("per_share_bonus"), ptr("rights_ratio"), ptr("rights_price"), string(summary)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ExDate < out[j].ExDate })
	return out, nil
}
