package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

// Only snapshot the fields this operation owns. In particular, do not copy
// prompts, limits or other private job settings into the other definition.
type splitBefore struct {
	Version     string          `json:"version"`
	Agents      json.RawMessage `json:"agents,omitempty"`
	Category    json.RawMessage `json:"category,omitempty"`
	Independent json.RawMessage `json:"value_independent,omitempty"`
	Cron        *string         `json:"cron,omitempty"`
	Enabled     *int            `json:"enabled,omitempty"`
	Trading     *int            `json:"trading_day_only,omitempty"`
}

type splitRecord struct {
	Version      string      `json:"version"`
	EffectiveDay string      `json:"effective_day"`
	Sector       splitBefore `json:"sector_before"`
	Value        splitBefore `json:"value_before"`
}

func (a *API) valueSplit(_ http.ResponseWriter, r *http.Request) (any, error) {
	if os.Getenv("WORKBENCH_READONLY") == "1" || strings.EqualFold(strings.TrimSpace(os.Getenv("WORKBENCH_MODE")), "readonly") {
		return nil, apiErr(http.StatusForbidden, "WRITE_READONLY", "只读实例不能切换任务绑定")
	}
	body, err := readBodyMap(r)
	if err != nil {
		return nil, err
	}
	if err := assertOnlyFields(body, "confirm", "action", "sector_version", "value_version"); err != nil {
		return nil, err
	}
	action, _ := body["action"].(string)
	sv, _ := body["sector_version"].(string)
	vv, _ := body["value_version"].(string)
	if body["confirm"] != true || (action != "split" && action != "rollback") || strings.TrimSpace(sv) == "" || strings.TrimSpace(vv) == "" {
		return nil, badRequest("请确认拆分或回退并提供两项任务的原版本")
	}
	ctx := r.Context()
	var result map[string]any
	err = a.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		var sector, value map[string]json.RawMessage
		var sectorID, valueID int64
		var schedule splitBefore
		stale := conflict("CONFLICT", "任务定义已变化或未登记，请刷新后核对")
		load := func(code, version string, id *int64, config *map[string]json.RawMessage, job *splitBefore) error {
			var raw string
			err := tx.QueryRowContext(ctx, `SELECT id,coalesce(config,'{}'),cron,enabled,trading_day_only FROM job_definition WHERE code=? AND updated_at=?`, code, version).Scan(id, &raw, &job.Cron, &job.Enabled, &job.Trading)
			if errors.Is(err, sql.ErrNoRows) {
				return stale
			}
			if err != nil {
				return err
			}
			text, err := a.store.Blobs.Resolve(raw)
			if err != nil {
				return err
			}
			if json.Unmarshal([]byte(text), config) != nil || *config == nil || string((*config)["retired"]) == "true" {
				return stale
			}
			return nil
		}
		if err := load("workbench_sector_analysis", sv, &sectorID, &sector, &splitBefore{}); err != nil {
			return err
		}
		if err := load(scheduler.ValueResearchJobCode, vv, &valueID, &value, &schedule); err != nil {
			return err
		}
		today := time.Now().In(shanghaiLocation()).Format(time.DateOnly)
		var busy, formal bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_run WHERE job_id IN (?,?) AND status IN ('prechecking','running','acquiring','queued','pending')),
			EXISTS(SELECT 1 FROM job_run WHERE job_id=? AND formal=1 AND target_date=?)`, sectorID, valueID, valueID, today).Scan(&busy, &formal); err != nil {
			return err
		}
		if busy || formal {
			return conflict("VALUE_SPLIT_BUSY", "板块或价值研究尚在运行，或今日已有正式价值研究，不能切换")
		}

		version := nowISO()
		var rec splitRecord
		var moved []string
		if action == "split" {
			if value["value_split"] != nil || string(value["value_independent"]) == "true" || (schedule.Enabled != nil && *schedule.Enabled != 0) {
				return conflict("VALUE_ALREADY_SPLIT", "价值研究已独立或已启用")
			}
			var keep []json.RawMessage
			var err error
			keep, moved, err = a.splitMembers(ctx, tx, sector["agents"])
			if err != nil {
				return err
			}
			rec = splitRecord{
				Version: version,
				Sector:  splitBefore{Version: sv, Agents: sector["agents"]},
				Value: splitBefore{Version: vv, Agents: value["agents"], Category: value["category"], Independent: value["value_independent"],
					Cron: schedule.Cron, Enabled: schedule.Enabled, Trading: schedule.Trading},
			}
			err = tx.QueryRowContext(ctx, `SELECT trade_date FROM market_trading_day WHERE trade_date>? AND is_open=1 ORDER BY trade_date LIMIT 1`, today).Scan(&rec.EffectiveDay)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && !validDate(rec.EffectiveDay)) {
				return conflict("VALUE_CALENDAR_MISSING", "未找到下一交易日，不能切换")
			}
			if err != nil {
				return err
			}
			sector["agents"] = json.RawMessage(marshalJSON(keep))
			value["agents"] = json.RawMessage(marshalJSON(moved))
			value["category"] = json.RawMessage(`"value"`)
			value["value_independent"] = json.RawMessage(`true`)
			value["value_split"] = json.RawMessage(marshalJSON(rec))
			expr, on := scheduler.ValueResearchCron, 1
			schedule.Cron, schedule.Enabled, schedule.Trading = &expr, &on, &on
		} else {
			if json.Unmarshal(value["value_split"], &rec) != nil || rec.Version != sv || rec.Version != vv || rec.Sector.Version == "" || rec.Value.Version == "" || rec.Sector.Agents == nil || string(value["value_independent"]) != "true" {
				return stale
			}
			sector["agents"] = rec.Sector.Agents
			delete(value, "value_split")
			for k, raw := range map[string]json.RawMessage{"agents": rec.Value.Agents, "category": rec.Value.Category, "value_independent": rec.Value.Independent} {
				if raw == nil {
					delete(value, k)
				} else {
					value[k] = raw
				}
			}
			schedule = rec.Value
		}
		save := func(id int64, config map[string]json.RawMessage) error {
			raw, err := json.Marshal(config)
			if err != nil {
				return err
			}
			stored, _, err := a.store.Blobs.MaybeOffload(string(raw), storage.DefaultOffloadThreshold)
			if err != nil {
				return err
			}
			var res sql.Result
			if id == sectorID {
				res, err = tx.ExecContext(ctx, `UPDATE job_definition SET config=?,updated_at=? WHERE id=? AND updated_at=?`, stored, version, id, sv)
			} else {
				res, err = tx.ExecContext(ctx, `UPDATE job_definition SET config=?,updated_at=?,cron=?,enabled=?,trading_day_only=? WHERE id=? AND updated_at=?`, stored, version, schedule.Cron, schedule.Enabled, schedule.Trading, id, vv)
			}
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return stale
			}
			return nil
		}
		if err := save(sectorID, sector); err != nil {
			return err
		}
		if err := save(valueID, value); err != nil {
			return err
		}
		result = map[string]any{"action": action, "sector_version": version, "value_version": version, "value_independent": action == "split"}
		if action == "split" {
			result["effective_day"], result["agents"] = rec.EffectiveDay, moved
		}
		return nil
	})
	return result, err
}

func (a *API) splitMembers(ctx context.Context, tx *sql.Tx, raw json.RawMessage) ([]json.RawMessage, []string, error) {
	var ids, keep []json.RawMessage
	var moved []string
	invalid := conflict("VALUE_BINDING_INVALID", "请核对板块绑定，需保留板块成员并有可拆出的价值派")
	if json.Unmarshal(raw, &ids) != nil || len(ids) > 32 {
		return nil, nil, invalid
	}
	for _, item := range ids {
		id, err := parsePositiveID(strings.Trim(string(item), `"`), "Agent ID")
		if err != nil {
			return nil, nil, invalid
		}
		var key, tools string
		var enabled bool
		err = tx.QueryRowContext(ctx, `SELECT p.preset_key,coalesce(a.status='enabled',0),coalesce((SELECT tools FROM agent_version WHERE agent_id=a.id ORDER BY version_no DESC,id DESC LIMIT 1),'[]')
			FROM agent_preset p LEFT JOIN agent a ON p.agent_id=a.id WHERE p.agent_id=? AND p.kind='subagent'`, id).Scan(&key, &enabled, &tools)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
		if !scheduler.IsValuePreset(key) {
			keep = append(keep, item)
			continue
		}
		if !enabled {
			return nil, nil, conflict("VALUE_MEMBER_DISABLED", key+" 已停用或不存在，请先人工核对板块绑定")
		}
		text, err := a.store.Blobs.Resolve(tools)
		if err != nil {
			return nil, nil, err
		}
		var permissions []string
		if json.Unmarshal([]byte(text), &permissions) != nil || !slices.Contains(permissions, "market") || !slices.Contains(permissions, "financial") || !slices.Contains(permissions, "valuation") {
			return nil, nil, conflict("VALUE_PERMISSION_MISSING", key+" 缺少行情、财报或估值权限，请核对最新版本")
		}
		if !slices.Contains(moved, idString(id)) {
			moved = append(moved, idString(id))
		}
	}
	if len(keep) == 0 || len(moved) == 0 {
		return nil, nil, invalid
	}
	return keep, moved, nil
}
