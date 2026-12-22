package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"hi-stock/backend/internal/storage"
)

const ValueResearchCron = "40 11 * * 1-5"

type ValuePlanMember struct {
	ID       string `json:"id"`
	Preset   string `json:"preset"`
	Enabled  bool   `json:"enabled"`
	Weekdays string `json:"weekdays"`
}

type ValuePlan struct {
	Independent  bool              `json:"independent"`
	Enabled      bool              `json:"enabled"`
	Members      []ValuePlanMember `json:"members"`
	EffectiveDay string            `json:"effective_day,omitempty"`
	Day          string            `json:"day"`
	Time         string            `json:"time"`
	State        string            `json:"state"`
	NextDay      string            `json:"next_day"`
	Note         string            `json:"note"`
	Presets      []string          `json:"presets"`
	NextPresets  []string          `json:"next_presets"`
	CanRun       bool              `json:"can_run"`
}

type valueRule struct {
	key  string
	days []time.Weekday
}

var valueSchedule = []valueRule{
	{"价值一-便宜与预期派", []time.Weekday{time.Tuesday, time.Friday}},
	{"价值二-企业质量派", []time.Weekday{time.Friday}},
	{"A股-价值派", []time.Weekday{time.Monday, time.Wednesday, time.Friday}},
}

func IsValuePreset(key string) bool {
	return slices.ContainsFunc(valueSchedule, func(r valueRule) bool { return r.key == key })
}

// ValuePlanAt previews today's plan without claiming a run.
func ValuePlanAt(ctx context.Context, store *storage.Store, now time.Time) (ValuePlan, error) {
	return valuePlanAt(ctx, store, now, false, true)
}

// ValuePlanForRun rechecks the admitted snapshot. Only terminal runs consume
// branches, so the executor's own running row does not invalidate its plan.
func ValuePlanForRun(ctx context.Context, store *storage.Store, now time.Time, formal bool) (ValuePlan, error) {
	return valuePlanAt(ctx, store, now, formal, false)
}

func valuePlanAt(ctx context.Context, store *storage.Store, now time.Time, formal, preview bool) (ValuePlan, error) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return ValuePlan{}, err
	}
	now = now.In(loc)
	p := ValuePlan{Day: now.Format(time.DateOnly), Time: "11:40", State: "unknown", Presets: []string{}, NextPresets: []string{}}
	if err := p.loadMembers(ctx, store); err != nil {
		return p, err
	}
	enabled := map[string]bool{}
	for _, m := range p.Members {
		if m.Enabled {
			enabled[m.Preset] = true
		}
	}
	if len(enabled) == 0 {
		p.State, p.Note = "idle", "未绑定已启用的价值派"
		return p, nil
	}
	// At most one prior week can contribute: a whole closed week expires its backlog.
	monday := now.AddDate(0, 0, -int((now.Weekday()+6)%7))
	rows, err := store.OLTP.Reader.QueryContext(ctx, `SELECT trade_date,is_open FROM market_trading_day
		WHERE trade_date>=? AND is_open IN (0,1) ORDER BY trade_date`, monday.AddDate(0, 0, -7).Format(time.DateOnly))
	if err != nil {
		return p, err
	}
	defer rows.Close()
	calendar := map[string]bool{}
	for rows.Next() {
		var day string
		var open bool
		if err := rows.Scan(&day, &open); err != nil {
			return p, err
		}
		calendar[day] = open
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	open, known := calendar[p.Day]
	if !known {
		p.Note = "今日交易日历缺失，暂不能确认计划"
		return p, nil
	}
	if preview && p.Independent && p.Day < p.EffectiveDay {
		p.State, p.Note = "idle", "独立正式计划自 "+p.EffectiveDay+" 起生效"
	} else if !open {
		p.State, p.Note = "closed", "今日休市"
	} else {
		p.Presets, known = valueDue(now, calendar, enabled)
		if !known {
			p.Note = "交易日历不完整，暂不能确认顺延计划"
			return p, nil
		}
		if len(p.Presets) == 0 {
			p.State, p.Note = "idle", "今日没有到期流派"
		} else {
			done, err := valuePlanCompleted(ctx, store, p.Day, formal || (preview && p.Independent))
			if err != nil {
				return p, err
			}
			if preview && p.Independent && now.Format("15:04") >= p.Time {
				tried, err := valuePlanCompleted(ctx, store, p.Day, false)
				if err != nil {
					return p, err
				}
				p.CanRun = slices.ContainsFunc(p.Presets, func(key string) bool { return !tried[key] })
			}
			p.Presets = slices.DeleteFunc(p.Presets, func(k string) bool { return done[k] })
			switch {
			case len(p.Presets) == 0:
				p.State, p.Note = "done", "今日计划已完成"
			case now.Format("15:04") < p.Time:
				p.State, p.Note = "upcoming", "今日 11:40 可按计划试跑"
			case formal:
				p.CanRun = p.Enabled && (p.EffectiveDay == "" || (isYMD(p.EffectiveDay) && p.Day >= p.EffectiveDay)) && now.Format("15:04") == p.Time && now.Weekday() != time.Saturday && now.Weekday() != time.Sunday
				if p.CanRun {
					p.State, p.Note = "due", "今日正式计划已到期"
				} else {
					p.State, p.Note = "idle", "当前不在正式计划时段"
				}
			case preview && p.Independent:
				p.State, p.Note = "due", "今日正式计划已到期"
			default:
				p.State, p.Note, p.CanRun = "due", "今日计划已到期，可手动试跑", true
			}
		}
	}
	for d := now.AddDate(0, 0, 1); ; d = d.AddDate(0, 0, 1) {
		day := d.Format(time.DateOnly)
		open, ok := calendar[day]
		if !ok {
			break
		}
		if open && (!preview || day >= p.EffectiveDay) {
			keys, ok := valueDue(d, calendar, enabled)
			if !ok {
				break
			}
			if len(keys) > 0 {
				p.NextDay, p.NextPresets = day, keys
				return p, nil
			}
		}
	}
	p.Note += "；交易日历不足，下一次待确认"
	return p, nil
}

// Walk back to the previous opening. Only include the prior week's closed
// tail if that week actually had an opening; merge occurrences by preset.
func valueDue(d time.Time, calendar, enabled map[string]bool) ([]string, bool) {
	start := d.AddDate(0, 0, -int((d.Weekday()+6)%7))
	limit := start.AddDate(0, 0, -7)
	for prev := d.AddDate(0, 0, -1); !prev.Before(limit); prev = prev.AddDate(0, 0, -1) {
		open, ok := calendar[prev.Format(time.DateOnly)]
		if !ok {
			// A gap cannot add any branches if all are already due this week.
			from := prev.AddDate(0, 0, 1)
			if from.Before(start) {
				from = start
			}
			keys := valueScheduledBetween(from, d, enabled)
			if len(keys) == len(enabled) {
				return keys, true
			}
			return []string{}, false
		}
		if open {
			return valueScheduledBetween(prev.AddDate(0, 0, 1), d, enabled), true
		}
	}
	return valueScheduledBetween(start, d, enabled), true
}

func valueScheduledBetween(from, d time.Time, enabled map[string]bool) []string {
	keys := []string{}
	for _, rule := range valueSchedule {
		if !enabled[rule.key] {
			continue
		}
		for day := from; !day.After(d); day = day.AddDate(0, 0, 1) {
			if slices.Contains(rule.days, day.Weekday()) {
				keys = append(keys, rule.key)
				break
			}
		}
	}
	return keys
}

func ValuePlanMembers(ctx context.Context, s *storage.Store) ([]ValuePlanMember, error) {
	var p ValuePlan
	err := p.loadMembers(ctx, s)
	return p.Members, err
}

func (p *ValuePlan) loadMembers(ctx context.Context, s *storage.Store) error {
	p.Members = []ValuePlanMember{}
	var raw string
	var active bool
	err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(config,'{}'), COALESCE(enabled=1 AND cron=?,0) FROM job_definition WHERE code=?`, ValueResearchCron, ValueResearchJobCode).Scan(&raw, &active)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if raw != "" {
		raw, err = s.Blobs.Resolve(raw)
		if err != nil {
			return err
		}
		var config struct {
			Independent bool `json:"value_independent"`
			Split       struct {
				Day string `json:"effective_day"`
			} `json:"value_split"`
		}
		if err := json.Unmarshal([]byte(raw), &config); err != nil {
			return err
		}
		p.Independent, p.Enabled = config.Independent, active && config.Independent
		if p.Independent {
			p.EffectiveDay = config.Split.Day
		}
	}
	if !p.Independent {
		err := s.OLTP.Reader.QueryRowContext(ctx, `SELECT COALESCE(config,'{}') FROM job_definition WHERE code='workbench_sector_analysis'`).Scan(&raw)
		if err == sql.ErrNoRows {
			raw = "{}"
		} else if err != nil {
			return err
		}
		raw, err = s.Blobs.Resolve(raw)
		if err != nil {
			return err
		}
	}
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT k.preset_key,a.id,
		COALESCE(json_type(?1,'$.agents')='array' AND CAST(a.id AS TEXT) IN (SELECT CAST(value AS TEXT) FROM json_each(?1,'$.agents') WHERE NOT ?2 OR type='text'),0)
		FROM agent_preset k JOIN agent a ON a.id=k.agent_id
		WHERE k.kind='subagent' AND a.status='enabled' AND EXISTS(SELECT 1 FROM agent_version WHERE agent_id=a.id)
		ORDER BY a.id`, raw, p.Independent)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var m ValuePlanMember
		if err := rows.Scan(&m.Preset, &m.ID, &m.Enabled); err != nil {
			return err
		}
		for _, rule := range valueSchedule {
			if rule.key != m.Preset {
				continue
			}
			var days []string
			for _, day := range rule.days {
				days = append(days, "周"+string([]rune("日一二三四五六")[day]))
			}
			m.Weekdays = strings.Join(days, "、")
			p.Members = append(p.Members, m)
		}
	}
	return rows.Err()
}

func valuePlanCompleted(ctx context.Context, s *storage.Store, day string, formalOnly bool) (map[string]bool, error) {
	rows, err := s.OLTP.Reader.QueryContext(ctx, `SELECT r.run_snapshot,r.artifacts FROM job_run r JOIN job_definition j ON j.id=r.job_id
		WHERE j.code=? AND r.target_date=? AND r.status IN ('success','partial','failed') AND r.formal=?
		AND r.run_snapshot IS NOT NULL AND r.artifacts IS NOT NULL`, ValueResearchJobCode, day, formalOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	done := map[string]bool{}
	for rows.Next() {
		var snapshot, artifacts string
		if err := rows.Scan(&snapshot, &artifacts); err != nil {
			return nil, err
		}
		snapshot, err = s.Blobs.Resolve(snapshot)
		if err != nil {
			return nil, err
		}
		var input struct {
			Planned bool `json:"value_planned"`
		}
		if err := json.Unmarshal([]byte(snapshot), &input); err != nil {
			return nil, err
		}
		if !input.Planned {
			continue
		}
		artifacts, err = s.Blobs.Resolve(artifacts)
		if err != nil {
			return nil, err
		}
		var branches []struct{ Kind, Status, Preset string }
		if err := json.Unmarshal([]byte(artifacts), &branches); err != nil {
			return nil, err
		}
		for _, b := range branches {
			if b.Kind == "value_branch" && b.Status == "completed" {
				done[b.Preset] = true
			}
		}
	}
	return done, rows.Err()
}
