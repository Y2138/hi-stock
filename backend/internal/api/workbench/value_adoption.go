package workbench

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"

	"hi-stock/backend/internal/httpserver"
)

func (w *Workbench) valueEligibility(ctx context.Context, s valueSource) (eligible, pooled bool, remaining int, reason string, err error) {
	return w.checkValueAdoption(ctx, w.store.OLTP.Reader, s, beijingDate(w.now()))
}

func (w *Workbench) checkValueAdoption(ctx context.Context, db valueReader, s valueSource, today string) (eligible, pooled bool, remaining int, reason string, err error) {
	var used int
	var already bool
	if err = db.QueryRowContext(ctx, sectorDailyUsage, s.Code, s.AgentID, today).Scan(&used, &already); err != nil {
		return
	}
	remaining = maxInt(2-used, 0)
	var status string
	var current bool
	err = db.QueryRowContext(ctx, `SELECT COALESCE((SELECT status FROM workbench_pool_entry
		WHERE pool='attention' AND instrument_code=? AND source_ref=?),''), EXISTS(
		SELECT 1 FROM agent_preset p JOIN agent a ON a.id=p.agent_id AND a.status='enabled'
		WHERE p.kind='subagent' AND p.preset_key IN ('价值一-便宜与预期派','价值二-企业质量派','A股-价值派')
		AND p.preset_key=? AND a.id=? AND
		(SELECT id FROM agent_version WHERE agent_id=a.id ORDER BY version_no DESC,id DESC LIMIT 1)=?)`,
		s.Code, s.SourceRef, s.Preset, s.AgentID, s.AgentVersionID).Scan(&status, &current)
	if err != nil {
		return
	}
	pooled = status == "active" || status == "review_required"
	switch {
	case !s.Formal || !s.Active || s.Status != "opportunity" || !strings.HasPrefix(s.SourceRef, "value:formal:"):
		reason = "仅可采纳正式、有效的价值机会"
	case s.ReviewRequired:
		reason = "需复核：" + strings.Join(s.ReviewReasons, "；")
	case s.ReviewGap != "":
		reason = s.ReviewGap
	case s.Day != today:
		reason = "仅可采纳当日机会，请先复核逻辑"
	case !current || s.AgentID <= 0 || s.AgentVersionID <= 0:
		reason = "原流派已停用或版本已变化，请先复核逻辑"
	case pooled:
		return
	case status != "":
		reason = "该来源已失效或已移除"
	case remaining == 0 && !already:
		reason = "该流派今日新增额度已满"
	default:
		instruments, e := w.duckInstrumentsByCodes(ctx, []string{s.Code})
		if e != nil {
			return false, false, remaining, "", e
		}
		if stock := instruments[s.Code]; stock.Kind != "stock" || stock.LifecycleStatus != "active" {
			reason = "标的不是当前有效股票"
		} else {
			eligible = true
		}
	}
	return
}

func (w *Workbench) valueAdoption(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	if err := w.requireWrite(); err != nil {
		return 0, nil, err
	}
	var req struct {
		SourceRef string `json:"source_ref"`
		RunID     string `json:"run_id"`
		Confirm   bool   `json:"confirm"`
	}
	if err := httpserver.ReadJSON(r, &req); err != nil {
		return 0, nil, err
	}
	if _, err := parseID(req.RunID); err != nil || !req.Confirm || strings.TrimSpace(req.SourceRef) == "" {
		return 0, nil, httpserver.BadRequest("请明确确认价值来源和运行版本")
	}
	ctx := r.Context()
	var code string
	created := false
	err := w.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		sources, err := w.valueSources(ctx, tx)
		if err != nil {
			return err
		}
		for _, s := range sources {
			if s.SourceRef != req.SourceRef || s.RunID != req.RunID {
				continue
			}
			today := beijingDate(w.now())
			eligible, pooled, _, reason, err := w.checkValueAdoption(ctx, tx, s, today)
			if err != nil {
				return err
			}
			if reason != "" {
				return adoptionConflict(reason)
			}
			code = s.Code
			if pooled {
				return nil
			}
			if !eligible || beijingDate(w.now()) != today {
				return adoptionConflict("候选或日期已变化，请刷新后重试")
			}
			result, err := w.addPoolEntryTx(ctx, tx, addPoolEntryInput{
				InstrumentCode: s.Code, AgentID: strconvFormat(s.AgentID), AgentVersionID: strconvFormat(s.AgentVersionID),
				SourceRunID: s.RunID, ValueSourceRef: s.SourceRef, Origin: "value_confirmed", EntryDate: today,
				AdoptedFromRunID: s.RunID, AdoptedBranchID: "agent:" + strconvFormat(s.AgentID), EnforceDailyLimit: true,
				Evidence: fmt.Sprintf("价值研究 %s｜%s 运行 #%s\n关注：%s\n假设：%s\n下次验证：%s", s.Preset, s.Day, s.RunID, s.WatchReason, s.Hypothesis, s.NextCheck), Invalidation: s.Counterexample,
			})
			if err != nil {
				return err
			}
			if result.RejectedReason != nil {
				return adoptionConflict(*result.RejectedReason)
			}
			created = !result.Idempotent
			return nil
		}
		return adoptionConflict("价值来源不存在或已更新，请刷新后重新确认")
	})
	if err != nil {
		return 0, nil, err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		if w.OnStockAdded != nil {
			w.OnStockAdded(code)
		}
	}
	return status, map[string]any{"created": created, "instrument_code": code, "source_ref": req.SourceRef, "run_id": req.RunID, "pooled": true}, nil
}
