package workbench

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"hi-stock/backend/internal/httpserver"
)

type sectorLimit struct {
	Boards int `json:"boards"`
	Stocks int `json:"stocks"`
}

func (v sectorLimit) valid() bool {
	return v.Boards >= 1 && v.Boards <= 30 && v.Stocks >= 1 && v.Stocks <= 10
}

type sectorLimitRow struct {
	AgentID string `json:"agent_id"`
	Name    string `json:"name"`
	sectorLimit
}

type sectorLimitView struct {
	UpdatedAt string           `json:"updated_at"`
	Branches  []sectorLimitRow `json:"branches"`
}

func (w *Workbench) sectorLimits(_ http.ResponseWriter, r *http.Request) (any, error) {
	ctx := r.Context()
	var body struct {
		Base   *string                `json:"base_updated_at"`
		Limits map[string]sectorLimit `json:"limits"`
	}
	writing := r.Method == http.MethodPut
	if writing {
		if err := w.requireWrite(); err != nil {
			return nil, err
		}
		var raw json.RawMessage
		if err := httpserver.ReadJSON(r, &raw); err != nil {
			return nil, err
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&body) != nil || body.Base == nil || len(body.Limits) == 0 {
			return nil, httpserver.BadRequest("请提供当前版本和有效的分支配置")
		}
		for _, v := range body.Limits {
			if !v.valid() {
				return nil, httpserver.BadRequest("板块上限须为 1–30 的整数，标的上限须为 1–10 的整数")
			}
		}
	}
	view := sectorLimitView{Branches: []sectorLimitRow{}}
	var q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	} = w.store.OLTP.Reader
	apply := func(tx *sql.Tx) error {
		if tx != nil {
			q = tx
		}
		var raw string
		var jobID int64
		err := q.QueryRowContext(ctx, `SELECT id,coalesce(config,'{}'),coalesce(updated_at,'') FROM job_definition WHERE code='workbench_sector_analysis'`).Scan(&jobID, &raw, &view.UpdatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return httpserver.NotFound("尚未登记板块分析任务")
		}
		if err != nil {
			return err
		}
		if writing && *body.Base != view.UpdatedAt {
			return httpserver.Conflict("板块任务配置已变化，请重新读取后再保存")
		}
		text, err := w.resolveText(raw)
		if err != nil {
			return err
		}
		// Keep unrelated values as raw JSON, including large integer identifiers.
		var config map[string]json.RawMessage
		if json.Unmarshal([]byte(text), &config) != nil || config == nil {
			return httpserver.BadRequest("板块任务原配置不可读，未更改配置")
		}
		var ids []json.RawMessage
		if a := config["agents"]; a != nil && (json.Unmarshal(a, &ids) != nil || len(ids) > 32) {
			return httpserver.BadRequest("板块任务的派别绑定无效")
		}
		limits := map[string]json.RawMessage{}
		if v := config["sector_limits"]; v != nil && (json.Unmarshal(v, &limits) != nil || limits == nil) {
			return httpserver.BadRequest("已有分支配置不可读")
		}
		seen := map[string]bool{}
		for _, item := range ids {
			id, err := strconv.ParseInt(strings.Trim(string(item), `"`), 10, 64)
			if err != nil || id <= 0 {
				return httpserver.BadRequest("板块任务的派别编号无效")
			}
			key := strconv.FormatInt(id, 10)
			if seen[key] {
				continue
			}
			seen[key] = true
			row := sectorLimitRow{AgentID: key, sectorLimit: sectorLimit{Boards: 1, Stocks: 1}}
			if err := q.QueryRowContext(ctx, `SELECT coalesce(name,'') FROM agent WHERE id=?`, id).Scan(&row.Name); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return httpserver.Conflict("原绑定派别已不存在，请先更新任务绑定")
				}
				return err
			}
			if row.Name, err = w.resolveText(row.Name); err != nil {
				return err
			}
			if update, ok := body.Limits[key]; ok {
				row.sectorLimit = update
				limits[key], err = json.Marshal(update)
				if err != nil {
					return err
				}
			} else if v := limits[key]; v != nil {
				if json.Unmarshal(v, &row.sectorLimit) != nil || !row.valid() {
					return httpserver.BadRequest("已有分支配置超出可用范围")
				}
			}
			view.Branches = append(view.Branches, row)
		}
		if !writing {
			return nil
		}
		for key := range body.Limits {
			if !seen[key] {
				return httpserver.BadRequest("仅可设置板块任务已经绑定的派别")
			}
		}
		config["sector_limits"], err = json.Marshal(limits)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(config)
		if err != nil {
			return err
		}
		stored, err := w.offloadText(string(encoded))
		if err != nil {
			return err
		}
		view.UpdatedAt = nowISO(w.now())
		_, err = tx.ExecContext(ctx, `UPDATE job_definition SET config=?,updated_at=? WHERE id=?`, stored, view.UpdatedAt, jobID)
		return err
	}
	if writing {
		return &view, w.store.OLTP.WithTx(ctx, apply)
	}
	return &view, apply(nil)
}
