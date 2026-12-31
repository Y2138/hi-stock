package executor

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

type sectorOpinion struct {
	Code      string `json:"code"`
	BoardCode string `json:"board_code"`
	Decision  string `json:"decision"`
	Reason    string `json:"reason"`
	Ref       string `json:"evidence_ref"`
}

func sectorOpinionsSpec() map[string]any {
	opinion := marketObject(map[string]any{
		"code":         marketJSONType("string"),
		"board_code":   marketJSONType("string"),
		"decision":     marketEnum("oppose", "insufficient"),
		"reason":       marketJSONType("string"),
		"evidence_ref": marketJSONType("string"),
	}, "code", "board_code", "decision", "reason", "evidence_ref")
	opinions := marketArray(opinion)
	opinions["maxItems"] = 8
	return opinions
}

func validateSectorOpinions(run sectorRun, state sectorState, visible map[string]bool, opinions []sectorOpinion) error {
	if len(opinions) == 0 {
		return nil
	}
	if len(opinions) > 8 {
		return errors.New("异议最多 8 条")
	}
	snap := run.snapshot()
	if snap == nil {
		return errors.New("缺少冻结行情快照，无法核验异议")
	}
	candidates := make(map[string]bool, len(state.Candidates))
	for _, candidate := range state.Candidates {
		candidates[candidate.Code] = true
	}
	seen := make(map[string]bool, len(opinions))
	for i := range opinions {
		opinion := &opinions[i]
		code, boardCode := strings.TrimSpace(opinion.Code), strings.TrimSpace(opinion.BoardCode)
		ref := strings.TrimSpace(opinion.Ref)
		if code == "" || boardCode == "" || code != opinion.Code || boardCode != opinion.BoardCode || ref != opinion.Ref {
			return errors.New("异议须填写股票代码和板块代码")
		}
		ref = strings.TrimPrefix(ref, boardCode+"/")
		opinion.Ref = ref
		if seen[code] {
			return fmt.Errorf("异议股票 %s 重复", code)
		}
		seen[code] = true
		if candidates[code] {
			return fmt.Errorf("异议股票 %s 与本派候选重叠", code)
		}
		board, registered := run.Boards[boardCode]
		if !registered || !slices.ContainsFunc(state.Boards, func(b sectorBoardPick) bool { return b.BoardCode == boardCode }) {
			return fmt.Errorf("板块 %s 未登记", boardCode)
		}
		if !snap.Eligible[boardCode] {
			return fmt.Errorf("板块 %s 不在冻结行情的可用范围内", boardCode)
		}
		if len(board.Members) == 0 {
			return fmt.Errorf("板块 %s 缺少冻结成员", boardCode)
		}
		if memberID := board.Members[code]; memberID <= 0 {
			return fmt.Errorf("股票 %s 不是板块 %s 的实际成员", code, boardCode)
		}
		stock, ok := snap.Stocks[code]
		if !ok || stock.Code != code || stock.Ref == "" {
			return fmt.Errorf("股票 %s 缺少冻结快照原始引用", code)
		}
		if !visible[boardCode+"/"+stock.Ref] || !visible[stock.Ref] {
			return errors.New("请先展开所属板块，核对实际返回的同股证据")
		}
		if ref != stock.Ref {
			return fmt.Errorf("异议股票 %s 的 evidence_ref=%q 无效，异议证据必须为同股快照原始引用 %s", code, ref, stock.Ref)
		}
		reason := strings.TrimSpace(opinion.Reason)
		if reason == "" {
			return fmt.Errorf("异议股票 %s 须填写理由", code)
		}
		if utf8.RuneCountInString(reason) > 180 {
			return fmt.Errorf("异议股票 %s 的理由超过 180 字", code)
		}
		if opinion.Decision != "oppose" && opinion.Decision != "insufficient" {
			return fmt.Errorf("异议股票 %s 的决策仅支持 oppose 或 insufficient", code)
		}
	}
	return nil
}
