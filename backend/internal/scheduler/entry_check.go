package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

const (
	EntryCheckJobCode = "workbench_entry_check"
	EntryCheckName    = "买点检查"
	EntryCheckCron    = "30 10 * * 1-5;0 14 * * 1-5"
)

var ErrEntryCheckUnavailable = errors.New("买点检查暂不可用")
var entryStock = regexp.MustCompile(`^[0-9]{6}\.(SH|SZ|BJ)$`)

// EnsureEntryCheck installs the schedule once; restarting must respect a manual stop.
func EnsureEntryCheck(ctx context.Context, store *storage.Store) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := store.OLTP.Exec(ctx, `INSERT INTO job_definition
  (code,name,cron,job_type,config,enabled,created_at,updated_at,trading_day_only,execution_scope)
  VALUES (?,?,?,'analysis','{"category":"entry"}',1,?,?,1,'global') ON CONFLICT(code) DO NOTHING`,
		EntryCheckJobCode, EntryCheckName, EntryCheckCron, now, now)
	return err
}

func EntryCheckCode(raw any) (string, error) {
	code, _ := raw.(string)
	code = strings.ToUpper(strings.TrimSpace(code))
	if !entryStock.MatchString(code) {
		return "", errors.New("code 必须是带交易所后缀的股票代码，如 000001.SZ")
	}
	return code, nil
}

func (s *Scheduler) entryCheckInput(ctx context.Context, input map[string]any, now time.Time) (map[string]any, error) {
	day := now.Format(time.DateOnly)
	if date, ok := input["target_date"]; ok && date != day {
		return nil, fmt.Errorf("%w：仅支持当日确认", ErrEntryCheckUnavailable)
	}
	var open bool
	err := s.store.OLTP.Reader.QueryRowContext(ctx, `SELECT is_open FROM market_trading_day WHERE trade_date=? AND is_open IN (0,1)`, day).Scan(&open)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w：今日交易日历缺失", ErrEntryCheckUnavailable)
	}
	if err != nil {
		return nil, err
	}
	if !open {
		return nil, fmt.Errorf("%w：今日休市", ErrEntryCheckUnavailable)
	}
	window, err := entryWindow(now)
	if err != nil {
		return nil, err
	}
	phase := "intraday"
	if window == "postclose" {
		phase = window
	}
	out := map[string]any{
		"async": boolField(input, "async"), "target_date": day, "domain": "entry", "session_phase": phase,
		"trigger_kind": "manual", "formal": false, "side_effect_policy": "none", "pipeline_protocol": EvidenceProtocol,
		"scope_key": "global", "entry_window": window,
	}
	if input["renew"] == true {
		if input["trigger_kind"] != "manual" || phase != "postclose" || input["review"] != nil || input["code"] != nil {
			return nil, fmt.Errorf("%w：更新观察计划仅限盘后手动执行", ErrEntryCheckUnavailable)
		}
		out["renew"], out["scope_key"] = true, "pool-renew"
	} else if review, ok := input["review"]; ok {
		if review != true || input["trigger_kind"] != "manual" || input["code"] != nil || phase != "postclose" {
			return nil, fmt.Errorf("%w：存量复核仅支持收盘后手动检查全池", ErrEntryCheckUnavailable)
		}
		out["review"], out["scope_key"] = true, "pool-review"
		if ref, ok := input["review_from"].(string); ok && ref != "" {
			out["review_from"] = ref
			out["scope_key"] = "pool-review:" + ref
		}
	} else if input["trigger_kind"] == "cron" {
		schedule, err := ParseCron(EntryCheckCron)
		if err != nil {
			return nil, err
		}
		at := now.Truncate(time.Minute).UTC().Format(time.RFC3339)
		if !schedule.Matches(now) || input["scheduled_for"] != at {
			return nil, fmt.Errorf("%w：已过本场确认时点", ErrEntryCheckUnavailable)
		}
		out["trigger_kind"], out["scheduled_for"] = "cron", at
	} else if raw, ok := input["code"]; ok {
		code, err := EntryCheckCode(raw)
		if err != nil {
			return nil, err
		}
		out["code"], out["scope_key"] = code, code
	}
	return out, nil
}

func entryWindow(now time.Time) (string, error) {
	clock := now.Format("15:04")
	switch {
	case clock < "09:30":
		return "", fmt.Errorf("%w：请在 09:30 开盘后再试", ErrEntryCheckUnavailable)
	case clock < "11:30":
		return "morning", nil
	case clock < "13:00":
		return "", fmt.Errorf("%w：午间休市，请在 13:00 后再试", ErrEntryCheckUnavailable)
	case clock < "15:00":
		return "afternoon", nil
	default:
		return "postclose", nil
	}
}
