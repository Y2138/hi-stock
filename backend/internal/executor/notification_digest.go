package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// Bound individual fields at sentence boundaries, never send the report or its evidence bundle.
func digestLine(text string, limit int) string {
	text = strings.Join(strings.Fields(strings.NewReplacer("**", "", "`", "", "# ", "").Replace(text)), " ")
	if len([]rune(text)) <= limit {
		return text
	}
	for i, r := range []rune(text)[:limit] {
		if strings.ContainsRune("。！？；", r) && i > 10 {
			return string([]rune(text)[:i+1])
		}
	}
	return string([]rune(text)[:limit]) + "…"
}

func marketDigest(ctx context.Context, s *storage.Store, id int64, code string) (string, string, error) {
	var day, raw, meta, comment string
	err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT i.for_date,coalesce(m.indices_json,'[]'),coalesce(m.recap_json,'{}'),coalesce(m.commentary_json,'{}') FROM market_analysis_result m JOIN analysis_run_index i ON i.run_id=m.run_id WHERE m.run_id=?`, id).Scan(&day, &raw, &meta, &comment)
	if err != nil {
		return "", "", err
	}
	var rows []marketConclusion
	var data struct {
		Bars      []marketBar `json:"index_values"`
		Rationale string      `json:"rationale"`
	}
	var c marketCommentary
	if json.Unmarshal([]byte(raw), &rows) != nil || json.Unmarshal([]byte(meta), &data) != nil || json.Unmarshal([]byte(comment), &c) != nil {
		return "", "", errors.New("行情摘要不可读")
	}
	title := "盘后预期"
	if code == "market_preopen_adjust" {
		title = "盘前调整"
	} else if code == "market_postclose_review" {
		return "大盘复盘", digestLine(data.Rationale, 320), nil
	}
	var lines []string
	if _, tail, ok := strings.Cut(c.Summary, "结论："); ok {
		c.Summary = tail
	}
	if first, _, _ := strings.Cut(c.Summary, "。"); first != "" {
		lines = append(lines, digestLine(first, 110))
	}
	var risk string
	var weakest *float64
	for _, row := range rows {
		name := row.IndexCode
		for _, b := range data.Bars {
			if b.Code == row.IndexCode {
				if b.Name != "" {
					name = b.Name
				}
				if b.Return != nil {
					name += fmt.Sprintf(" 收盘 %+.2f%%", *b.Return)
					if row.Judgement != nil && row.Judgement.Risk != "" && (weakest == nil || *b.Return < *weakest) {
						weakest = b.Return
						risk = b.Name + "：" + digestLine(row.Judgement.Risk, 130)
					}
				}
				break
			}
		}
		var line string
		if code == "market_preopen_adjust" {
			line = row.Opening
		} else {
			for _, sc := range row.Scenarios {
				if sc.Key == "base" && sc.Path != nil {
					p := sc.Path
					line = fmt.Sprintf("盘中 %g–%g，收 %g–%g", p.Low, p.High, p.CloseLow, p.CloseHigh)
				}
			}
		}
		if line == "" && row.Judgement != nil {
			line = row.Judgement.Outlook
		}
		if line != "" {
			lines = append(lines, name+"｜"+digestLine(line, 115))
		}
	}
	if len(lines) == 0 {
		return "", "", nil
	}
	if risk != "" {
		lines = append(lines, "\n重点看"+risk)
	}
	return title, fmt.Sprintf("%s 基准情景\n%s\n\n大盘结论 #%d", day, strings.Join(lines, "\n"), id), nil
}

func sectorDigest(ctx context.Context, s *storage.Store, id int64) (string, error) {
	var raw, day string
	if err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT r.artifacts,i.for_date FROM job_run r JOIN analysis_run_index i ON i.run_id=r.id WHERE r.id=?`, id).Scan(&raw, &day); err != nil {
		return "", err
	}
	var artifacts []struct {
		Kind   string `json:"kind"`
		Review struct {
			Status string             `json:"status"`
			Items  []sectorReviewItem `json:"items"`
		} `json:"review"`
		Slots map[string]struct {
			AgentID string `json:"agent_id"`
			Status  string `json:"status"`
			Output  *struct {
				Shortlist *sectorReview `json:"shortlist"`
			} `json:"output"`
		} `json:"slots"`
	}
	if err := sectorDecode(s, raw, &artifacts); err != nil {
		return "", err
	}
	formatItem := func(prefix string, item sectorReviewItem) string {
		if strings.TrimSpace(item.Condition) == "" {
			return ""
		}
		var name string
		_ = s.OLTP.Reader.QueryRowContext(ctx, `SELECT name FROM market_instrument WHERE code=? AND kind='stock'`, item.Code).Scan(&name)
		if name == "" {
			name = item.Code
		}
		head := fmt.Sprintf("%s %s", prefix, name)
		condition, risk := item.Condition, item.Risk
		if p := item.Plan; p != nil {
			if p.Low <= 0 || p.High < p.Low || p.EntryScore < 1 || p.EntryScore > 100 {
				return ""
			}
			head += fmt.Sprintf("｜%s %.2f–%.2f 元 · 进场 %d/100", p.Window, p.Low, p.High, p.EntryScore)
			if strings.HasPrefix(condition, "次日") {
				if _, tail, ok := strings.Cut(condition, "；"); ok {
					condition = tail
				}
			}
			if p.Stop > 0 && p.Stop < p.Low {
				risk = fmt.Sprintf("计划止损 %.2f 元", p.Stop)
			}
		}
		if risk == "" {
			return ""
		}
		return head + "\n" + digestLine(condition, 160) + "\n风险：" + digestLine(risk, 100)
	}
	for _, a := range artifacts {
		if a.Kind != "agent_branches" {
			continue
		}
		var blocks []string
		if a.Review.Status == "complete" {
			slices.SortStableFunc(a.Review.Items, func(a, b sectorReviewItem) int { return a.Rank - b.Rank })
			for _, item := range a.Review.Items {
				if item.Rank < 1 || item.Rank > 3 {
					continue
				}
				if block := formatItem(fmt.Sprintf("%d.", item.Rank), item); block != "" {
					blocks = append(blocks, block)
				}
			}
		} else if a.Review.Status == "" {
			slotKeys := make([]string, 0, len(a.Slots))
			for k := range a.Slots {
				slotKeys = append(slotKeys, k)
			}
			slices.Sort(slotKeys)
			for _, k := range slotKeys {
				slot := a.Slots[k]
				if slot.Status != "success" || slot.Output == nil || slot.Output.Shortlist == nil {
					continue
				}
				var agentName string
				_ = s.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(name,'') FROM agent WHERE id=?`, slot.AgentID).Scan(&agentName)
				if agentName == "" {
					agentName = "Agent #" + slot.AgentID
				}
				items := slices.Clone(slot.Output.Shortlist.Items)
				slices.SortStableFunc(items, func(a, b sectorReviewItem) int { return a.Rank - b.Rank })
				for _, item := range items {
					if item.Rank < 1 || item.Rank > branchShortlistLimit {
						continue
					}
					if block := formatItem(fmt.Sprintf("[%s #%d]", agentName, item.Rank), item); block != "" {
						blocks = append(blocks, block)
					}
				}
			}
		}
		if len(blocks) == 0 {
			return "", nil
		}
		return fmt.Sprintf("%s 观察清单 · 高开越过区间不追\n\n%s\n\n入区仍需确认，不代表成交。板块分析 #%d", day, strings.Join(blocks, "\n\n"), id), nil
	}
	return "", nil
}

// Explicitly resend a reviewed edition of an already delivered strategy topic.
// No arbitrary message, recipient, prior day, or unconfigured subscription is accepted.
func FeishuDigestHandler(s *storage.Store) http.HandlerFunc {
	return httpserver.Wrap(func(_ http.ResponseWriter, r *http.Request) (any, error) {
		var arg struct {
			Run      int64  `json:"run_id"`
			Original int64  `json:"delivery_id"`
			Confirm  string `json:"confirm"`
		}
		if err := httpserver.ReadJSON(r, &arg); err != nil {
			return nil, err
		}
		ctx := r.Context()
		day := time.Now().In(marketTZ).Format(time.DateOnly)
		var code string
		var rev int64
		var formal bool
		err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT d.code,n.channel_revision,i.formal FROM job_run r JOIN job_definition d ON d.id=r.job_id JOIN analysis_run_index i ON i.run_id=r.id JOIN notification_delivery n ON n.kind=d.code JOIN notification_setting cfg ON cfg.singleton=1
   WHERE n.id=? AND n.channel='strategy' AND n.status='sent' AND n.channel_revision=coalesce(cfg.strategy_revision,cfg.revision,0) AND n.event_key LIKE 'run:%' AND date(n.created_at,'+8 hours')=? AND r.id=? AND r.target_date=? AND r.status='success' AND i.target_date=r.target_date AND i.sub_kind='postclose' AND i.status IN ('complete','partial') AND d.code IN ('market_postclose_expectation','workbench_sector_analysis') AND (i.formal=1 OR r.trigger_kind='manual')`, arg.Original, day, arg.Run, day).Scan(&code, &rev, &formal)
		if err != nil {
			return nil, httpserver.BadRequest("需当天同任务、原策略通道的已送达记录和完整运行")
		}
		title, body := "板块精选", ""
		if code == sectorTask {
			body, err = sectorDigest(ctx, s, arg.Run)
		} else {
			title, body, err = marketDigest(ctx, s, arg.Run, code)
		}
		if err != nil || body == "" {
			return nil, httpserver.BadRequest("没有可补发的精选")
		}
		if !formal {
			title += " · 手动复核版"
		}
		content := scheduler.FeishuDigestText(title, day, body)
		out := map[string]any{"content": content}
		if arg.Confirm != "" {
			if arg.Confirm != content {
				return nil, httpserver.BadRequest("摘要已变化，请重新预览")
			}
			id, err := scheduler.QueueFeishuDigest(ctx, s, code, fmt.Sprintf("digest:%d:run:%d", arg.Original, arg.Run), content, &rev)
			if err != nil {
				return nil, httpserver.BadRequest("通道或订阅不可用，未入队")
			}
			out["delivery_id"] = id
		}
		return out, nil
	})
}
