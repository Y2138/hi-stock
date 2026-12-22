package executor

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type sectorLimits struct {
	Boards int `json:"boards"`
	Stocks int `json:"stocks"`
}

// Only first attempts read the current configuration. Both numbers are then
// saved on the frozen identity, independently of the daily pool quota.
func (b *sectorIdentity) freezeLimits(config map[string]json.RawMessage) error {
	limits := sectorLimits{Boards: 1, Stocks: 1}
	if raw, ok := config[strconv.FormatInt(b.Agent, 10)]; ok {
		if err := json.Unmarshal(raw, &limits); err != nil || !limits.valid() {
			return fmt.Errorf("SECTOR_LIMITS_INVALID: Agent #%d 的板块上限须为 1–30，股票上限须为 1–10", b.Agent)
		}
	}
	b.BoardLimit, b.StockLimit = limits.Boards, limits.Stocks
	return nil
}

func (l sectorLimits) valid() bool {
	return l.Boards >= 1 && l.Boards <= 30 && l.Stocks >= 1 && l.Stocks <= 10
}

// Zero values identify a snapshot from before limits were configurable.
const sectorCandidateLimit = 2

func (b sectorIdentity) limits() sectorLimits {
	if b.BoardLimit == 0 && b.StockLimit == 0 {
		return sectorLimits{Boards: 30, Stocks: sectorCandidateLimit}
	}
	return sectorLimits{Boards: b.BoardLimit, Stocks: b.StockLimit}
}

func (l sectorLimits) rule() string {
	return fmt.Sprintf("本派别本次运行最多选 %d 个板块；股票跨板块、跨批次合计最多 %d 只。两项均为上限，可交 0 个板块、0 只股票，不凑数。", l.Boards, l.Stocks)
}

func (b sectorIdentity) systemPrompt() string {
	text := strings.TrimSpace(b.Prompt + "\n\n" + b.Workflow)
	// Remove the obsolete stock cap from the built-in workflow without
	// changing stored prompt revisions or the independent daily pool rule.
	text = strings.ReplaceAll(text, "本派别每次运行跨板块、跨批次合计最多推荐 2 只，", "")
	return text + "\n\n本轮推荐数量以冻结配置为准，优先于前文的推荐数量要求。" + b.limits().rule() + "每日入池名额独立计算，不限制研究候选数。"
}
