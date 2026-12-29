package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/scheduler"
	"hi-stock/backend/internal/storage"
)

type scheduledTaskSpec struct {
	Code           string
	Name           string
	Group          string
	Category       string
	JobType        string
	Cron           string
	TradingDayOnly bool
	Pipeline       string
	LegacyCode     string
	LegacyEnabled  bool
	Requires       []string
	Deadline       string
	ExpectedBy     string
	HistoricalRun  bool
	Purpose        string
}

var scheduledTasks = []scheduledTaskSpec{
	{Code: scheduler.EntryCheckJobCode, Name: scheduler.EntryCheckName, Group: "agent", Category: "entry", JobType: "analysis", Cron: scheduler.EntryCheckCron, TradingDayOnly: true, Purpose: "按已有研究来源确认入场条件，不评分、不写池、不通知。"},
	{Code: "data_market_catalog", Name: "标的、板块目录与交易日历", Group: "data", Category: "data", JobType: "datasource", Cron: "10 7 * * 1-5", TradingDayOnly: true, Pipeline: "market_catalog_sync", LegacyCode: "market_catalog_sync", LegacyEnabled: true, Purpose: "同步股票、指数、板块目录、行业与概念清单、交易日历。"},
	{Code: "data_board_membership", Name: "板块成分（行业与概念）", Group: "data", Category: "data", JobType: "datasource", Cron: "30 7 * * 1", TradingDayOnly: true, Pipeline: "board_membership_sync", LegacyCode: "board_membership_sync", LegacyEnabled: true, Purpose: "同步行业与概念成分及其有效时点。"},
	{Code: "workbench_collect_daily", Name: "股票/指数/板块日线与 30 分钟线", Group: "data", Category: "data", JobType: "datasource", Cron: "15 17 * * 1-5", TradingDayOnly: true, Pipeline: "daily_market_update", LegacyCode: "daily_data_update", LegacyEnabled: true, HistoricalRun: true, Purpose: "收盘后写入当日与历史缺口行情。"},
	{Code: "data_market_structure", Name: "市场结构（涨跌停、龙虎榜）", Group: "data", Category: "data", JobType: "datasource", Cron: "10 17 * * 1-5", TradingDayOnly: true, Pipeline: "daily_market_structure", LegacyCode: "daily_market_structure", LegacyEnabled: true, HistoricalRun: true, Purpose: "同步涨跌停、龙虎榜等结构数据集。"},
	{Code: "data_market_funds", Name: "资金数据（融资、北向成交与 ETF 份额）", Group: "data", Category: "data", JobType: "datasource", Cron: "30 8,17 * * 1-5", TradingDayOnly: true, HistoricalRun: true, Purpose: "采集交易所融资余额、北向总成交额和 ETF 份额。"},
	{Code: "data_futures_daily", Name: "期货日更（合约、主连、仓单）", Group: "data", Category: "data", JobType: "datasource", Cron: "10 17,18,20 * * 1-5", TradingDayOnly: true, Pipeline: "futures_daily_sync", LegacyCode: "futures_daily_sync", LegacyEnabled: true, HistoricalRun: true, Purpose: "同步期货合约、主连映射、日线与仓单。"},
	{Code: "workbench_indicators_refresh", Name: "行情指标刷新", Group: "data", Category: "data", JobType: "datasource", Cron: "10 18 * * 1-5", TradingDayOnly: true, HistoricalRun: true, Purpose: "按真实指标服务重算当日缺指标行情。"},
	{Code: "data_full_indicators", Name: "全市场指标周度重算", Group: "data", Category: "data", JobType: "datasource", Cron: "30 5 * * 6", Pipeline: "full_market_indicator_refresh", LegacyCode: "weekly_full_market_indicators", LegacyEnabled: true, Purpose: "重算并持久化全市场股性缓存，日线技术指标按需计算。"},
	{Code: "data_value_candidate", Name: "价值候选数据（成分、行情、财报、估值）", Group: "data", Category: "data", JobType: "datasource", Cron: "40 6 * * 6", Pipeline: "value_candidate_sync", LegacyCode: "value_candidate_sync", LegacyEnabled: true, Requires: []string{"collect"}, Purpose: "同步价值候选范围的成分、行情、财报、估值与公司行动。"},
	{Code: "market_news_preopen", Name: "盘前消息采集", Group: "agent", Category: "market", JobType: "analysis", Cron: "45 8 * * 1-5", TradingDayOnly: true, ExpectedBy: "09:20", Requires: []string{"collect"}, Purpose: "开盘前核验公开消息并冻结快照，供盘前调整引用。"},
	{Code: "market_preopen_adjust", Name: "盘前预期调整", Group: "agent", Category: "market", JobType: "analysis", Cron: "5 9 * * 1-5", TradingDayOnly: true, Deadline: "09:30", ExpectedBy: "09:20", Purpose: "开盘前用盘后预期与已核消息产出盘前版本。"},
	{Code: "market_postclose_review", Name: "盘后复盘", Group: "agent", Category: "market", JobType: "analysis", Cron: "35 17 * * 1-5", TradingDayOnly: true, HistoricalRun: true, Purpose: "对照上一开市日预期与当日盘前调整复盘全天走势。"},
	{Code: "market_postclose_expectation", Name: "盘后大盘预期", Group: "agent", Category: "market", JobType: "analysis", Cron: "45 17 * * 1-5", TradingDayOnly: true, HistoricalRun: true, Purpose: "针对下一开市日给出概率预期与失效条件。"},
	{Code: "workbench_sector_analysis", Name: "板块分析与筛选", Group: "agent", Category: "sector", JobType: "analysis", Cron: "55 17 * * 1-5", TradingDayOnly: true, HistoricalRun: true, Purpose: "按所选子 Agent 独立分析板块并提交候选结论。"},
	// 主题研究：5 条主题任务 20:00 并行，1 条汇总任务 21:00 兜底；口径见 specs/主题研究/评审说明.md 第 1 节。
	{Code: "topic_nonferrous", Name: "有色金属主题研究", Group: "agent", Category: "sector", JobType: "analysis", Cron: "0 20 * * 1-5", TradingDayOnly: true, HistoricalRun: true, Requires: []string{"collect"}, Purpose: "铜 / 锂 / 金 / 铝四条并行分支的盘后主题研究，逐标的给 1–100 进场推荐度与四档结论。"},
	{Code: "topic_steel", Name: "钢铁主题研究", Group: "agent", Category: "sector", JobType: "analysis", Cron: "0 20 * * 1-5", TradingDayOnly: true, HistoricalRun: true, Requires: []string{"collect"}, Purpose: "钢铁行业供需、吨钢利润与三家半锚标的的盘后主题研究。"},
	{Code: "topic_pv", Name: "光伏设备主题研究", Group: "agent", Category: "sector", JobType: "analysis", Cron: "0 20 * * 1-5", TradingDayOnly: true, HistoricalRun: true, Requires: []string{"collect"}, Purpose: "光伏设备行业与迈为股份（不可交易，仅观察）的盘后主题研究。"},
	{Code: "topic_livestock", Name: "养殖主题研究", Group: "agent", Category: "sector", JobType: "analysis", Cron: "0 20 * * 1-5", TradingDayOnly: true, HistoricalRun: true, Requires: []string{"collect"}, Purpose: "生猪养殖行业与牧原股份、神农集团的盘后主题研究。"},
	{Code: "topic_electronics", Name: "消费电子主题研究", Group: "agent", Category: "sector", JobType: "analysis", Cron: "0 20 * * 1-5", TradingDayOnly: true, HistoricalRun: true, Requires: []string{"collect"}, Purpose: "消费电子行业与立讯精密的盘后主题研究。"},
	{Code: "topic_daily_digest", Name: "主题研究每日汇总与邮件", Group: "agent", Category: "sector", JobType: "analysis", Cron: "0 21 * * 1-5", TradingDayOnly: true, HistoricalRun: true, Purpose: "汇总当日全部主题结论、较前日变化与缺项，落库并发送晚间决策邮件；Barrier 也会提前触发。"},
	{Code: "ops_private_backup", Name: "私有备份", Group: "ops", Category: "ops", JobType: "worker", Cron: "30 2 * * *", Requires: []string{"export"}, Purpose: "导出完整私有备份并保留校验记录。"},
	{Code: "workbench_memory_cleanup", Name: "记忆清理建议", Group: "ops", Category: "ops", JobType: "analysis", Cron: "40 18 * * 1-5", TradingDayOnly: true, Purpose: "只生成归档建议与复验提醒，不自动归档。"},
	{Code: "workbench_experience_distill", Name: "经验提炼", Group: "agent", Category: "analysis", JobType: "analysis", Cron: "30 18 * * 5", TradingDayOnly: true, Purpose: "每周五盘后结合周线行情指标、近两周消息与已核验预测，提炼跨周普适经验提案进入待审核队列；也支持手动投喂观点提炼。"},
}

// realtimeTasks are manual-only tasks: no cron, triggered from the realtime page.
// They reuse the scheduled pipelines with run_mode=realtime and formal=false.
var realtimeTasks = []scheduledTaskSpec{
	{Code: scheduler.ValueResearchJobCode, Name: "价值研究", Group: "agent", Category: "value", JobType: "analysis", Purpose: "复用板块任务中的预置价值流派，独立研究公司。仅当天手动试跑，不入池、不通知。"},
	{Code: "realtime_market_analysis", Name: "盘中大盘分析", Group: "agent", Category: "market", JobType: "analysis", Purpose: "盘中按当前行情复核大盘走势、结构强弱与风险位。"},
	{Code: "realtime_sector_analysis", Name: "盘中板块分析", Group: "agent", Category: "sector", JobType: "analysis", Purpose: "盘中按当前板块强弱筛选候选板块与个股。"},
	{Code: "workbench_pool_review", Name: "系统关注池复核", Group: "agent", Category: "sector", JobType: "analysis", Purpose: "按目标日行情逐来源复核当前关注。"},
	{Code: "workbench_watch_research", Name: "自选研究复核", Group: "agent", Category: "sector", JobType: "analysis", Purpose: "按目标日行情逐标的复核自选研究结论。"},
}

// realtimeTaskByCode indexes the manual-only task catalog.
var realtimeTaskByCode = func() map[string]scheduledTaskSpec {
	out := make(map[string]scheduledTaskSpec, len(realtimeTasks))
	for _, spec := range realtimeTasks {
		out[spec.Code] = spec
	}
	return out
}()

// allTaskSpecs is the full catalog (scheduled + realtime) used for prompt,
// agent-binding and agent-option lookups.
var allTaskSpecs = func() []scheduledTaskSpec {
	out := make([]scheduledTaskSpec, 0, len(scheduledTasks)+len(realtimeTasks))
	out = append(out, scheduledTasks...)
	out = append(out, realtimeTasks...)
	return out
}()

var scheduledTaskByCode = func() map[string]scheduledTaskSpec {
	out := make(map[string]scheduledTaskSpec, len(allTaskSpecs))
	for _, spec := range allTaskSpecs {
		out[spec.Code] = spec
	}
	return out
}()

// isRealtimeOnlyTask reports whether a catalog entry is only ever triggered by
// a user action, so its definition may be enabled without owning a cron.
func isRealtimeOnlyTask(code string) bool {
	return code == experienceDistillJobCode
}

// manualOnlyTaskCodes are catalogued but never registered as cron definitions.
func isManualOnlyTask(code string) bool {
	_, ok := realtimeTaskByCode[code]
	return ok
}

// manualOnlyCodePlaceholders renders the manual-only task codes as SQL
// placeholders for a literal IN list (codes are compile-time constants).
func manualOnlyCodePlaceholders() string {
	codes := make([]string, 0, len(realtimeTaskByCode))
	for code := range realtimeTaskByCode {
		codes = append(codes, "'"+code+"'")
	}
	if len(codes) == 0 {
		return "''"
	}
	return strings.Join(codes, ", ")
}

var manualTaskCodes = map[string]struct{}{
	"workbench_attention": {}, "workbench_research": {}, "workbench_watch_research": {},
	"realtime_market_analysis": {}, "realtime_sector_analysis": {},
}

const valueOwnerRule = "价值研究按板块任务绑定及预置键自动解析执行 Agent，不接受单独绑定"
const valuePurpose = "交易日 11:40 按独立绑定和流派计划执行到期研究。手动触发仅作当天试跑。"

var ownerResolvedTasks = map[string]struct {
	Label      string
	ManagePath string
}{
	scheduler.EntryCheckJobCode: {Label: scheduler.EntryCheckName, ManagePath: "/pool"},
	"workbench_pool_review":     {Label: "系统关注池复核", ManagePath: "/pool"},
	"workbench_watch_research":  {Label: "自选研究复核", ManagePath: "/watch"},
}

var retiredTaskScopes = map[string][]string{
	"retired": {
		"ultra_short_auction_watch", "value_monthly_rank", "cross_strategy_selection", "daily_plan_flow",
		"evening_plan_preview", "first_board_intraday_scan", "limit_up_close_scan",
		"nightly_sector_opportunity_scan", "pre_market_news_scan", "swing_signal_scan",
		"two_year_reversal_scan", "value_anchor_opportunity_scan",
		"copper_inventory_signal_review", "copper_left_launch_signal_scan",
		"lithium_warehouse_signal_review", "position_intraday_watch", "ultra_short_exit_watch",
		"ultra_short_watch_observe", "workbench_market_expectation",
	},
	"replaced": {
		"market_catalog_sync", "board_membership_sync", "daily_data_update", "daily_market_structure",
		"futures_daily_sync", "commodity_copper_sync", "commodity_copper_inventory_sync",
		"commodity_copper_macro_sync", "commodity_lithium_warehouse_sync", "value_candidate_sync",
		"weekly_full_market_indicators",
	},
	"dropped": {"data_copper_contract", "data_copper_inventory", "data_copper_macro", "data_lithium_warehouse"},
	"copper_lithium": {
		"commodity_copper_sync", "commodity_copper_inventory_sync", "commodity_copper_macro_sync",
		"commodity_lithium_warehouse_sync", "copper_inventory_signal_review",
		"copper_left_launch_signal_scan", "lithium_warehouse_signal_review",
	},
}

func init() {
	all := make([]string, 0)
	seen := map[string]struct{}{}
	for _, scope := range []string{"retired", "replaced", "dropped", "copper_lithium"} {
		for _, code := range retiredTaskScopes[scope] {
			if _, ok := seen[code]; ok {
				continue
			}
			seen[code] = struct{}{}
			all = append(all, code)
		}
	}
	retiredTaskScopes["all"] = all
}

type jobDefinition struct {
	ID             int64
	Code           string
	Name           string
	Cron           string
	JobType        string
	Config         any
	storedConfig   sql.NullString // Original value for compare-and-swap, including blob references.
	Enabled        bool
	CreatedAt      string
	UpdatedAt      string
	PromptID       any
	Purpose        any
	Phase          any
	Priority       any
	StrategyCode   any
	AgentRole      any
	TradingDayOnly bool
	ExecutionScope string
}

func scheduledTaskName(code string) string {
	if spec, ok := scheduledTaskByCode[code]; ok {
		return spec.Name
	}
	return code
}

var taskGroups = map[string]struct{}{
	"scheduled": {}, "realtime": {}, "data": {}, "ops": {},
}

func (d *jobDefinition) independentValue() bool {
	if d == nil || d.Code != scheduler.ValueResearchJobCode {
		return false
	}
	config, _ := d.Config.(map[string]any)
	return config["value_independent"] == true
}

func (d *jobDefinition) manualOnly() bool {
	return isManualOnlyTask(d.Code) && !d.independentValue()
}

func (d *jobDefinition) taskGroup(spec scheduledTaskSpec) string {
	if d.manualOnly() {
		return "realtime"
	}
	switch spec.Group {
	case "ops":
		return "ops"
	case "data":
		return "data"
	default:
		return "scheduled"
	}
}

func (a *API) jobsList(_ http.ResponseWriter, r *http.Request) (any, error) {
	group := strings.TrimSpace(r.URL.Query().Get("group"))
	if group != "" {
		if _, ok := taskGroups[group]; !ok {
			return nil, badRequest("group 只能是 scheduled / realtime / data / ops")
		}
	}
	definitions, err := a.listJobDefinitions(context.Background(), false)
	if err != nil {
		return nil, err
	}
	byCode := make(map[string]jobDefinition, len(definitions))
	for _, definition := range definitions {
		byCode[definition.Code] = definition
	}
	out := make([]map[string]any, 0, len(allTaskSpecs))
	for _, spec := range allTaskSpecs {
		definition, registered := byCode[spec.Code]
		if !registered {
			definition = syntheticJobDefinition(spec)
		}
		if group != "" && definition.taskGroup(spec) != group {
			continue
		}
		view, err := a.enrichedJobView(context.Background(), definition)
		if err != nil {
			return nil, err
		}
		if !registered {
			// Unregistered catalog entries carry no definition row identifiers.
			view["id"] = nil
			view["created_at"] = nil
			view["updated_at"] = nil
		}
		view["registered"] = registered
		out = append(out, view)
	}
	return out, nil
}

func syntheticJobDefinition(spec scheduledTaskSpec) jobDefinition {
	config := map[string]any{}
	if spec.Pipeline != "" {
		config["pipeline"] = spec.Pipeline
	}
	return jobDefinition{
		Code: spec.Code, Name: spec.Name, Cron: spec.Cron, JobType: spec.JobType,
		Config: config, Enabled: false, TradingDayOnly: spec.TradingDayOnly,
		ExecutionScope: "global", Purpose: spec.Purpose,
	}
}

func (a *API) jobsLegacy(http.ResponseWriter, *http.Request) (any, error) {
	definitions, err := a.listJobDefinitions(context.Background(), true)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(definitions))
	for _, definition := range definitions {
		if _, scheduled := scheduledTaskByCode[definition.Code]; scheduled {
			continue
		}
		if _, manual := manualTaskCodes[definition.Code]; manual {
			continue
		}
		view, err := a.enrichedJobView(context.Background(), definition)
		if err != nil {
			return nil, err
		}
		view["unsupported"] = true
		out = append(out, view)
	}
	return out, nil
}

func (a *API) tasksRegister(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	created := make([]string, 0)
	existing := make([]string, 0)
	err := a.store.OLTP.WithTx(context.Background(), func(tx *sql.Tx) error {
		for _, spec := range allTaskSpecs {
			if isManualOnlyTask(spec.Code) {
				// Manual-only tasks keep a definition row (owner-resolved agent
				// binding, live lookups) but must never own a cron.
				now := nowISO()
				if _, err := tx.ExecContext(context.Background(),
					`INSERT INTO job_definition
					   (code, name, cron, job_type, config, enabled, created_at, updated_at, trading_day_only, execution_scope)
					 VALUES (?, ?, '', ?, '{}', 0, ?, ?, ?, 'global')
					 ON CONFLICT(code) DO UPDATE SET name = excluded.name, updated_at = excluded.updated_at
					   WHERE job_definition.cron = ''`,
					spec.Code, spec.Name, spec.JobType, now, now, boolInt(spec.TradingDayOnly),
				); err != nil {
					return err
				}
				existing = append(existing, spec.Code)
				continue
			}
			config := map[string]any{}
			entryCheck := spec.Code == scheduler.EntryCheckJobCode
			if entryCheck {
				config["category"] = spec.Category
			}
			if spec.Pipeline != "" {
				config["pipeline"] = spec.Pipeline
			}
			if isRealtimeOnlyTask(spec.Code) {
				// Realtime-only tasks may register an enabled definition: it is
				// the 幂等投喂目标 for the experience-distill form and carries no
				// cron, so the scheduler never picks it up on its own.
				config["trigger_mode"] = "realtime"
			}
			now := nowISO()
			result, err := tx.ExecContext(context.Background(),
				`INSERT INTO job_definition
				   (code, name, cron, job_type, config, enabled, created_at, updated_at, trading_day_only, execution_scope)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'global')
				 ON CONFLICT(code) DO NOTHING`,
				spec.Code, spec.Name, spec.Cron, spec.JobType, marshalJSON(config), boolInt(entryCheck), now, now, boolInt(spec.TradingDayOnly),
			)
			if err != nil {
				return err
			}
			affected, _ := result.RowsAffected()
			if affected > 0 {
				created = append(created, spec.Code)
			} else {
				existing = append(existing, spec.Code)
				if _, err := tx.ExecContext(context.Background(),
					`UPDATE job_definition
					    SET cron = ?, name = ?, trading_day_only = ?, updated_at = ?
					  WHERE code = ? AND cron = '0 18 * * *' AND config = '{}' AND enabled = 0`,
					spec.Cron, spec.Name, boolInt(spec.TradingDayOnly), now, spec.Code,
				); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, map[string]any{"created": created, "existing": existing}, nil
}

func (a *API) tasksRetire(_ http.ResponseWriter, r *http.Request) (any, error) {
	body, err := readBodyMap(r)
	if err != nil {
		return nil, err
	}
	if err := assertOnlyFields(body, "scope"); err != nil {
		return nil, err
	}
	scope := "retired"
	if value, ok := body["scope"].(string); ok && strings.TrimSpace(value) != "" {
		scope = strings.TrimSpace(value)
	}
	codes, ok := retiredTaskScopes[scope]
	if !ok {
		return nil, badRequest("scope 只能是 retired / replaced / dropped / copper_lithium / all")
	}
	removed := make([]string, 0)
	retired := make([]string, 0)
	absent := make([]string, 0)
	err = a.store.OLTP.WithTx(context.Background(), func(tx *sql.Tx) error {
		for _, code := range codes {
			var id int64
			err := tx.QueryRowContext(context.Background(),
				"SELECT id FROM job_definition WHERE code = ?", code,
			).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				absent = append(absent, code)
				continue
			}
			if err != nil {
				return err
			}
			var runs int64
			if err := tx.QueryRowContext(context.Background(),
				"SELECT count(*) FROM job_run WHERE job_id = ?", id,
			).Scan(&runs); err != nil {
				return err
			}
			if runs == 0 {
				if _, err := tx.ExecContext(context.Background(), "DELETE FROM job_definition WHERE id = ?", id); err != nil {
					return err
				}
				removed = append(removed, code)
				continue
			}
			var rawConfig sql.NullString
			if err := tx.QueryRowContext(context.Background(),
				"SELECT config FROM job_definition WHERE id = ?", id,
			).Scan(&rawConfig); err != nil {
				return err
			}
			config := map[string]any{}
			if rawConfig.Valid {
				if value, err := a.resolveJSON(rawConfig, map[string]any{}); err == nil {
					if object, ok := value.(map[string]any); ok {
						config = object
					}
				} else {
					return err
				}
			}
			config["retired"] = true
			storedConfig, _, err := a.store.Blobs.MaybeOffload(marshalJSON(config), storage.DefaultOffloadThreshold)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(context.Background(),
				"UPDATE job_definition SET enabled = 0, config = ?, updated_at = ? WHERE id = ?",
				storedConfig, nowISO(), id,
			); err != nil {
				return err
			}
			retired = append(retired, code)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"removed": removed, "retired": retired, "absent": absent}, nil
}

func (a *API) jobControl(_ http.ResponseWriter, r *http.Request) (any, error) {
	body, err := readBodyMap(r)
	if err != nil {
		return nil, err
	}
	if err := assertOnlyFields(body, "enabled", "base_updated_at"); err != nil {
		return nil, err
	}
	enabled, ok := body["enabled"].(bool)
	if !ok {
		return nil, badRequest("enabled 必须是布尔值")
	}
	base, ok := body["base_updated_at"].(string)
	if !ok || strings.TrimSpace(base) == "" {
		return nil, badRequest("base_updated_at 必须是时间字符串")
	}
	if err := validateTimestampString(base, "base_updated_at"); err != nil {
		return nil, err
	}
	code := strings.TrimSpace(r.PathValue("code"))
	current, err := a.findJobByCode(context.Background(), code)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, notFound("NOT_FOUND", "未知作业 code："+code)
	}
	if enabled && current.manualOnly() {
		return nil, conflict("MANUAL_ONLY_TASK", fmt.Sprintf("「%s」是实时任务，只能手动触发，不能开启定时", scheduledTaskName(code)))
	}
	if !sameTimestamp(current.UpdatedAt, base) {
		return nil, conflict("CONFLICT", "作业定义已被其他会话更新，请刷新后重试")
	}
	now := nowISO()
	result, err := a.store.OLTP.Writer.ExecContext(context.Background(),
		`UPDATE job_definition SET enabled = ?, updated_at = ? WHERE code = ? AND config IS ? AND COALESCE(updated_at,'') = ?`,
		boolInt(enabled), now, code, current.storedConfig, current.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return nil, conflict("CONFLICT", "作业定义已被其他会话更新，请刷新后重试")
	}
	current.Enabled = enabled
	current.UpdatedAt = now
	return jobBaseView(current), nil
}

func (a *API) jobSchedule(_ http.ResponseWriter, r *http.Request) (any, error) {
	body, err := readBodyMap(r)
	if err != nil {
		return nil, err
	}
	if err := assertOnlyFields(body, "cron", "trading_day_only", "enabled", "base_updated_at"); err != nil {
		return nil, err
	}
	base, ok := body["base_updated_at"].(string)
	if !ok || strings.TrimSpace(base) == "" {
		return nil, badRequest("base_updated_at 必须是时间字符串")
	}
	if err := validateTimestampString(base, "base_updated_at"); err != nil {
		return nil, err
	}
	code := strings.TrimSpace(r.PathValue("code"))
	current, err := a.findJobByCode(context.Background(), code)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, notFound("NOT_FOUND", "未知作业 code："+code)
	}
	if current.manualOnly() {
		return nil, conflict("MANUAL_ONLY_TASK", fmt.Sprintf("「%s」是实时任务，只能手动触发，不参与定时排程", scheduledTaskName(code)))
	}
	cron := current.Cron
	tradingDayOnly := current.TradingDayOnly
	enabled := current.Enabled
	changes := 0
	cronProvided := false
	tradingProvided := false
	if raw, exists := body["cron"]; exists {
		value, ok := raw.(string)
		if !ok {
			return nil, badRequest("cron 必须是字符串")
		}
		cron = strings.TrimSpace(value)
		if code == scheduler.EntryCheckJobCode {
			if cron != scheduler.EntryCheckCron {
				return nil, badRequest("买点检查固定在交易日 10:30、14:00 执行，仅支持启停")
			}
		} else if _, err := parseCron(cron); err != nil {
			return nil, badRequest("cron 非法：" + err.Error())
		}
		changes++
		cronProvided = true
	}
	if raw, exists := body["trading_day_only"]; exists {
		value, ok := raw.(bool)
		if !ok {
			return nil, badRequest("trading_day_only 必须是布尔值")
		}
		tradingDayOnly = value
		changes++
		tradingProvided = true
	}
	if raw, exists := body["enabled"]; exists {
		value, ok := raw.(bool)
		if !ok {
			return nil, badRequest("enabled 必须是布尔值")
		}
		enabled = value
		changes++
	}
	if changes == 0 {
		return nil, badRequest("至少提供 cron、enabled 或 trading_day_only 之一")
	}
	if current.independentValue() && (cron != scheduler.ValueResearchCron || !tradingDayOnly) {
		return nil, badRequest("价值研究固定在交易日 11:40 检查到期流派，仅支持启停")
	}
	if spec, ok := scheduledTaskByCode[code]; ok {
		if tradingProvided && spec.TradingDayOnly && !tradingDayOnly {
			return nil, badRequest(fmt.Sprintf("「%s」按业务日历固定开市日执行，不能改为休市日也跑；需要调整的是执行时点，不是业务日历", spec.Name))
		}
		if cronProvided && spec.Deadline != "" {
			if err := assertCronDeadline(cron, spec.Deadline, spec.Name); err != nil {
				return nil, err
			}
		}
	}
	if !sameTimestamp(current.UpdatedAt, base) {
		return nil, conflict("CONFLICT", "作业定义已被其他会话更新，请刷新后重试")
	}
	now := nowISO()
	result, err := a.store.OLTP.Writer.ExecContext(context.Background(),
		`UPDATE job_definition SET cron = ?, trading_day_only = ?, enabled = ?, updated_at = ? WHERE code = ? AND config IS ? AND COALESCE(updated_at,'') = ?`,
		cron, boolInt(tradingDayOnly), boolInt(enabled), now, code, current.storedConfig, current.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return nil, conflict("CONFLICT", "作业定义已被其他会话更新，请刷新后重试")
	}
	current.Cron = cron
	current.TradingDayOnly = tradingDayOnly
	current.Enabled = enabled
	current.UpdatedAt = now
	return jobBaseView(current), nil
}

func (a *API) jobAgentsGet(_ http.ResponseWriter, r *http.Request) (any, error) {
	return a.readTaskAgents(context.Background(), strings.TrimSpace(r.PathValue("code")))
}

// nil means the original, unrestricted binding rules still apply. Check again
// inside the write transaction so a concurrent split or disable cannot leak through.
func (a *API) eligibleJobAgents(ctx context.Context, q queryer, code string) ([]string, error) {
	if code != scheduler.ValueResearchJobCode && code != "workbench_sector_analysis" {
		return nil, nil
	}
	value, err := a.jobByCode(ctx, q, scheduler.ValueResearchJobCode)
	if err != nil || !value.independentValue() {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT a.id, COALESCE(p.preset_key,'') FROM agent a
		LEFT JOIN agent_preset p ON p.agent_id=a.id AND p.kind='subagent'
		WHERE a.status='enabled' AND EXISTS(SELECT 1 FROM agent_version WHERE agent_id=a.id) ORDER BY a.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id, key string
		if err := rows.Scan(&id, &key); err != nil {
			return nil, err
		}
		if scheduler.IsValuePreset(key) == (code == scheduler.ValueResearchJobCode) {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

func (a *API) jobAgentsSet(_ http.ResponseWriter, r *http.Request) (any, error) {
	code := strings.TrimSpace(r.PathValue("code"))
	spec, ok := scheduledTaskByCode[code]
	if !ok {
		return nil, notFound("TASK_NOT_FOUND", fmt.Sprintf("任务 %s 不在任务目录里", code))
	}
	if spec.Group != "agent" {
		return nil, apiErr(http.StatusBadRequest, "AGENT_BINDING_NOT_APPLICABLE", fmt.Sprintf("「%s」是数据/运维任务，不绑定 Agent", spec.Name))
	}
	definition, err := a.findJobByCode(r.Context(), code)
	if err != nil {
		return nil, err
	}
	if code == scheduler.ValueResearchJobCode && !definition.independentValue() {
		return nil, apiErr(http.StatusBadRequest, "AGENT_BINDING_BY_OWNER", valueOwnerRule)
	}
	if owner, exists := ownerResolvedTasks[code]; exists {
		return nil, apiErr(http.StatusBadRequest, "AGENT_BINDING_BY_OWNER",
			fmt.Sprintf("「%s」按来源/标的归属解析执行 Agent，不接受任务级统一绑定；请到 %s 维护", owner.Label, owner.ManagePath))
	}
	body, err := readBodyMap(r)
	if err != nil {
		return nil, err
	}
	if err := assertOnlyFields(body, "agent_ids", "base_updated_at"); err != nil {
		return nil, err
	}
	rawIDs, ok := body["agent_ids"].([]any)
	if !ok {
		return nil, badRequest("agent_ids 必须是数组")
	}
	base, ok := body["base_updated_at"].(string)
	if !ok || strings.TrimSpace(base) == "" {
		return nil, badRequest("base_updated_at 必须是时间字符串")
	}
	if err := validateTimestampString(base, "base_updated_at"); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rawIDs))
	seen := map[string]struct{}{}
	for _, raw := range rawIDs {
		value, ok := raw.(string)
		if !ok {
			return nil, badRequest("agent_ids 必须是字符串数组")
		}
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		ids = append(ids, value)
	}
	if spec.Category == "market" {
		if len(ids) != 1 {
			return nil, apiErr(http.StatusBadRequest, "MARKET_SINGLE_AGENT", "大盘任务只能绑定唯一的系统主 Agent")
		}
		main, err := a.mainAgentStatus(context.Background())
		if err != nil {
			return nil, err
		}
		agent, _ := main["agent"].(*agentView)
		if agent == nil {
			return nil, conflict("MAIN_AGENT_MISSING", "系统还没有指定主 Agent，先在 Agent 管理里设定")
		}
		if ids[0] != agent.ID {
			return nil, apiErr(http.StatusBadRequest, "MARKET_AGENT_MUST_BE_MAIN",
				fmt.Sprintf("大盘任务只能绑定系统主 Agent（当前是「%s」）", agent.Name))
		}
	} else {
		if len(ids) == 0 {
			return nil, badRequest("至少选择一个 Agent")
		}
		if len(ids) > 6 {
			return nil, badRequest("单个任务最多绑定 6 个 Agent")
		}
		for _, idText := range ids {
			agentID, err := parsePositiveID(idText, "agent id")
			if err != nil {
				return nil, err
			}
			if _, err := a.resolveAgentVersion(context.Background(), agentID); err != nil {
				return nil, apiErr(http.StatusBadRequest, "AGENT_UNAVAILABLE", fmt.Sprintf("Agent %s 不可用（停用或没有版本）", idText))
			}
		}
	}
	if definition == nil {
		return nil, notFound("TASK_NOT_FOUND", fmt.Sprintf("任务 %s 还没有登记定义", code))
	}
	if !sameTimestamp(definition.UpdatedAt, base) {
		return nil, conflict("CONFLICT", "任务定义已被其他会话更新，请刷新后重试")
	}
	config, _ := definition.Config.(map[string]any)
	if config == nil {
		config = map[string]any{}
	}
	config["agents"] = ids
	now := nowISO()
	storedConfig, _, err := a.store.Blobs.MaybeOffload(marshalJSON(config), storage.DefaultOffloadThreshold)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	err = a.store.OLTP.WithTx(ctx, func(tx *sql.Tx) error {
		eligible, err := a.eligibleJobAgents(ctx, tx, code)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if eligible != nil && !containsString(eligible, id) {
				return badRequest("价值研究仅支持已启用的三派预置 Agent，板块分析不能绑定价值派")
			}
		}
		result, err := tx.ExecContext(ctx,
			`UPDATE job_definition SET config = ?, updated_at = ?
			 WHERE id = ? AND code = ? AND config IS ? AND COALESCE(updated_at, '') = ?`,
			storedConfig, now, definition.ID, code, definition.storedConfig, definition.UpdatedAt,
		)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected == 0 {
			return conflict("CONFLICT", "任务定义已被其他会话更新，请刷新后重试")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a.readTaskAgents(ctx, code)
}

func (a *API) jobTrigger(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	code := strings.TrimSpace(r.PathValue("code"))
	body, err := readBodyMap(r)
	if err != nil {
		return 0, nil, err
	}
	input := map[string]any{}
	if code == scheduler.EntryCheckJobCode {
		if err := assertOnlyFields(body, "code", "target_date", "review", "review_from", "renew"); err != nil {
			return 0, nil, err
		}
		if renew, ok := body["renew"]; ok {
			if renew != true || len(body) != 1 {
				return 0, nil, badRequest("更新观察计划仅支持 renew=true")
			}
			input["renew"] = true
		}
		if value, ok := body["review_from"]; ok {
			ref, _ := value.(string)
			if _, err := parsePositiveID(ref, "review_from"); err != nil || body["review"] != true {
				return 0, nil, badRequest("请提供原存量复核运行号")
			}
			input["review_from"] = ref
		}
		if review, ok := body["review"]; ok {
			if _, hasCode := body["code"]; review != true || hasCode {
				return 0, nil, badRequest("存量复核仅支持全池 review=true")
			}
			input["review"] = true
		}
		today := time.Now().In(shanghaiLocation()).Format(time.DateOnly)
		if date, ok := body["target_date"]; ok && date != today {
			return 0, nil, badRequest("买点检查仅支持当日")
		}
		if raw, ok := body["code"]; ok {
			stock, err := scheduler.EntryCheckCode(raw)
			if err != nil {
				return 0, nil, badRequest(err.Error())
			}
			input["code"] = stock
		}
		input["target_date"], input["trigger_kind"] = today, "manual"
		input["formal"], input["side_effect_policy"] = false, "none"
	} else if code == scheduler.ValueResearchJobCode {
		if err := assertOnlyFields(body, "target_date", "planned"); err != nil {
			return 0, nil, err
		}
		if value, exists := body["planned"]; exists {
			planned, ok := value.(bool)
			if !ok {
				return 0, nil, badRequest("planned 必须是布尔值")
			}
			input["planned"] = planned
		}
		today := time.Now().In(shanghaiLocation()).Format(time.DateOnly)
		if day, ok := body["target_date"]; ok && day != today {
			return 0, nil, badRequest("价值研究仅支持当天手动试跑")
		}
		input["target_date"], input["trigger_kind"] = today, "manual"
		input["formal"], input["side_effect_policy"] = false, "none"
	} else if err := assertOnlyFields(body, "target_date", "simulation", "rerun", "source_run_id"); err != nil {
		return 0, nil, err
	}
	if raw, exists := body["target_date"]; exists {
		value, ok := raw.(string)
		if !ok || !validDate(value) {
			return 0, nil, badRequest("target_date 必须是 YYYY-MM-DD")
		}
		input["target_date"] = value
	}
	for _, key := range []string{"simulation", "rerun"} {
		if raw, exists := body[key]; exists {
			value, ok := raw.(bool)
			if !ok {
				return 0, nil, badRequest(key + " 必须是布尔值")
			}
			if value {
				input[key] = true
			}
		}
	}
	if raw, exists := body["source_run_id"]; exists {
		value, ok := raw.(string)
		if !ok || !regexp.MustCompile(`^[1-9]\d{0,18}$`).MatchString(value) {
			return 0, nil, badRequest("原运行编号必须是字符串")
		}
		input["source_run_id"] = value
	}
	definition, err := a.findJobByCode(context.Background(), code)
	if err != nil {
		return 0, nil, err
	}
	if definition == nil {
		return 0, nil, notFound("NOT_FOUND", "未知作业 code："+code)
	}
	if a.hooks.TriggerJob == nil || (a.hooks.HasHandler != nil && !a.hooks.HasHandler(code)) {
		return 0, nil, conflict("EXECUTOR_NOT_CONFIGURED", "该任务没有接入真实执行器：拒绝执行")
	}
	result, err := a.hooks.TriggerJob(r.Context(), code, input)
	if errors.Is(err, scheduler.ErrEntryCheckUnavailable) {
		return 0, nil, conflict("ENTRY_CHECK_UNAVAILABLE", err.Error())
	}
	if errors.Is(err, scheduler.ErrValuePlanUnavailable) {
		return 0, nil, conflict("VALUE_PLAN_UNAVAILABLE", err.Error())
	}
	if err != nil {
		return 0, nil, err
	}
	if result == nil {
		result = map[string]any{}
	}
	return http.StatusAccepted, result, nil
}

func (a *API) jobPrompt(_ http.ResponseWriter, r *http.Request) (any, error) {
	code := strings.TrimSpace(r.PathValue("code"))
	definition, err := a.findJobByCode(context.Background(), code)
	if err != nil {
		return nil, err
	}
	if definition == nil {
		// Manual-only tasks (realtime) may exist only in the catalog until they
		// are first triggered, so fall back to the synthetic definition.
		if spec, ok := scheduledTaskByCode[code]; ok {
			synthetic := syntheticJobDefinition(spec)
			definition = &synthetic
		}
	}
	if definition == nil {
		return nil, notFound("NOT_FOUND", "任务定义不存在")
	}
	base, err := a.taskWorkflow(context.Background(), a.store.OLTP.Reader, code)
	if err != nil {
		return nil, err
	}
	if r.URL.Query().Get("detail") != "1" {
		if base == nil {
			return json.RawMessage("null"), nil
		}
		return workflowJSON(base), nil
	}
	spec := scheduledTaskByCode[code]
	instruction := spec.Purpose
	if definition.independentValue() {
		instruction = valuePurpose
	}
	if instruction == "" {
		instruction = fmt.Sprintf("执行任务 %s。", scheduledTaskName(code))
	}
	agents, err := a.promptAgentOptions(context.Background(), definition, base, spec)
	if err != nil {
		return nil, err
	}
	var baseView any
	if base != nil {
		baseView = map[string]any{
			"revision_id": idString(base.RevisionID), "revision_no": base.RevisionNo, "content": base.Content,
		}
	}
	ownerRule := any(nil)
	if owner, ok := ownerResolvedTasks[code]; ok {
		ownerRule = owner.Label + "按业务归属执行，以下为当前可用身份"
	}
	if code == scheduler.ValueResearchJobCode && !definition.independentValue() {
		ownerRule = valueOwnerRule
	}
	return map[string]any{
		"base": baseView, "instruction": instruction, "agents": agents, "owner_rule": ownerRule,
	}, nil
}

func (a *API) promptAgentOptions(ctx context.Context, definition *jobDefinition, base *taskWorkflowVersion, spec scheduledTaskSpec) ([]map[string]any, error) {
	if spec.Group != "agent" || spec.Code == scheduler.ValueResearchJobCode && !definition.independentValue() {
		return []map[string]any{}, nil
	}
	config, _ := definition.Config.(map[string]any)
	boundIDs := stringSliceFromConfig(config, "agents")
	candidates := make(map[string]struct{}, len(boundIDs)+1)
	if _, ownerResolved := ownerResolvedTasks[definition.Code]; ownerResolved {
		records, err := a.queryAgents(ctx, "")
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			if record.Status == "enabled" {
				candidates[idString(record.ID)] = struct{}{}
			}
		}
	} else {
		for _, id := range boundIDs {
			candidates[id] = struct{}{}
		}
	}
	if spec.Category == "market" {
		main, err := a.mainAgentStatus(ctx)
		if err != nil {
			return nil, err
		}
		if agent, _ := main["agent"].(*agentView); agent != nil {
			candidates[agent.ID] = struct{}{}
		}
	}
	out := make([]map[string]any, 0, len(candidates))
	for idText := range candidates {
		id, err := parsePositiveID(idText, "agent id")
		if err != nil {
			continue
		}
		agent, err := a.getAgent(ctx, id, false)
		if err != nil {
			continue
		}
		if agent.Current == nil {
			continue
		}
		override, err := a.effectiveTaskPrompt(ctx, id, definition.Code)
		if err != nil {
			return nil, err
		}
		effective := override
		source := "inherit"
		if effective == nil {
			effective = base
		} else {
			source = "agent"
		}
		var workflow any
		if effective != nil {
			workflow = map[string]any{
				"source": source, "revision_id": idString(effective.RevisionID),
				"revision_no": effective.RevisionNo, "content": effective.Content,
			}
		}
		tools := promptStageTools(definition.Code, spec.Category, agent.Current.Tools)
		out = append(out, map[string]any{
			"id": agent.ID, "name": agent.Name, "status": agent.Status,
			"version_no": agent.Current.VersionNo, "role_prompt": agent.Current.PromptContent,
			"workflow": workflow, "tools": tools,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i]["name"].(string)) < strings.ToLower(out[j]["name"].(string))
	})
	return out, nil
}

func promptStageTools(code, category string, tools []string) []string {
	stage := "sector"
	if code == "market_news_preopen" {
		stage = "news"
	} else if category == "market" {
		stage = "market"
	} else if category == "value" {
		stage = "value"
	}
	allowed := map[string]map[string]struct{}{
		"value": {"market": {}, "financial": {}, "valuation": {}, "web_search": {}, "web_fetch": {}},
		"market": {
			"market": {}, "indicator": {}, "memory": {},
			"submit_market_commentary": {}, "submit_market_conclusion": {},
			"web_search": {}, "web_fetch": {},
		},
		"sector": {
			"market": {}, "indicator": {}, "board": {}, "financial": {}, "valuation": {},
			"memory": {}, "submit_sector_selection": {}, "web_search": {}, "web_fetch": {},
		},
		"news": {"web_search": {}, "web_fetch": {}, "submit_market_news": {}},
	}
	_, ownerResolved := ownerResolvedTasks[code]
	out := make([]string, 0, len(tools))
	for _, tool := range tools {
		if ownerResolved {
			if strings.HasPrefix(tool, "submit_") {
				continue
			}
			out = append(out, tool)
			continue
		}
		if code == "market_postclose_review" && strings.HasPrefix(tool, "submit_") {
			continue
		}
		if _, ok := allowed[stage][tool]; ok {
			out = append(out, tool)
		}
	}
	if stage == "value" {
		out = append(out, "submit_value_research")
	}
	return out
}

func (a *API) effectiveTaskPrompt(ctx context.Context, agentID int64, taskCode string) (*taskWorkflowVersion, error) {
	var promptID int64
	err := a.store.OLTP.Reader.QueryRowContext(ctx,
		"SELECT prompt_id FROM agent_task_prompt WHERE agent_id = ? AND task_code = ?", agentID, taskCode,
	).Scan(&promptID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var version taskWorkflowVersion
	var content sql.NullString
	err = a.store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT p.id, r.id, r.revision_no, COALESCE(r.sha256, ''), r.content
		   FROM job_prompt p JOIN job_prompt_revision r ON r.id = p.current_revision_id
		  WHERE p.id = ?`, promptID,
	).Scan(&version.PromptID, &version.RevisionID, &version.RevisionNo, &version.SHA256, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	version.Content, err = a.resolveRequiredText(content.String)
	if err != nil {
		return nil, err
	}
	return &version, nil
}

func (a *API) jobRuns(_ http.ResponseWriter, r *http.Request) (any, error) {
	code := strings.TrimSpace(r.PathValue("code"))
	definition, err := a.findJobByCode(context.Background(), code)
	if err != nil {
		return nil, err
	}
	if definition == nil {
		return nil, notFound("NOT_FOUND", "未知作业 code："+code)
	}
	targetDate := r.URL.Query().Get("date")
	if targetDate != "" && !validDate(targetDate) {
		return nil, badRequest("目标日无效")
	}
	limit, err := parseLimit(r, 50, 500)
	if err != nil {
		return nil, err
	}
	// Datasource pulls live in data_job_run; agent and ops runs in job_run.
	if definition.JobType == "datasource" {
		return a.listDataJobRuns(context.Background(), definition.Code, limit, targetDate)
	}
	return a.listJobRuns(context.Background(), definition, limit, targetDate)
}

func (a *API) allJobRuns(_ http.ResponseWriter, r *http.Request) (any, error) {
	limit, err := parseLimit(r, 50, 500)
	if err != nil {
		return nil, err
	}
	beforeID := r.URL.Query().Get("before_id")
	if beforeID != "" {
		if !regexp.MustCompile(`^[1-9]\d{0,18}$`).MatchString(beforeID) {
			return nil, badRequest("分页的运行编号无效")
		}
		if _, err := strconv.ParseInt(beforeID, 10, 64); err != nil {
			return nil, badRequest("分页的运行编号无效")
		}
	}
	args := []any{}
	// GET /api/job-runs reports job_run only: datasource pulls are served by
	// GET /api/data-job-runs so both streams keep their own #1 numbering.
	where := []string{"d.job_type IS NULL OR d.job_type != 'datasource'"}
	if beforeID != "" {
		where = append(where, "r.id < ?")
		args = append(args, beforeID)
	}
	rows, err := a.store.OLTP.Reader.QueryContext(context.Background(),
		`SELECT r.id, d.name, d.code, r.status, r.target_date, r.trigger_kind,
		        r.started_at, r.scheduled_for, r.created_at, r.run_snapshot,coalesce(r.scope_key,'')
		   FROM job_run r JOIN job_definition d ON d.id = r.job_id
		  WHERE `+strings.Join(where, " AND ")+`
		  ORDER BY r.id DESC`, args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id int64
		var taskName, taskCode sql.NullString
		var status, targetDate sql.NullString
		var triggerKind sql.NullString
		var startedAt, scheduledFor, createdAt, runSnapshot sql.NullString
		var scope string
		if err := rows.Scan(&id, &taskName, &taskCode, &status, &targetDate, &triggerKind, &startedAt, &scheduledFor, &createdAt, &runSnapshot, &scope); err != nil {
			return nil, err
		}
		if scheduler.IsResearchShadow(scope) {
			taskName.String = "影子研究 · " + map[string]string{"trend_shadow": "趋势波段", "market_shadow": "大盘研判", "chip_shadow": "筹码短线", "relay_shadow": "情绪接力"}[scope]
		}
		snapshot, err := a.resolveJSON(runSnapshot, map[string]any{})
		if err != nil {
			return nil, err
		}
		if snapshotBoolean(snapshot, "shadow_product") {
			continue
		}
		items = append(items, map[string]any{
			"id": idString(id), "task_name": taskName.String, "task_code": taskCode.String, "status": status.String,
			"target_date": targetDate.String, "trigger_kind": triggerKind.String,
			"started_at": nullString(startedAt), "scheduled_for": nullString(scheduledFor),
			"created_at": createdAt.String,
		})
		if len(items) > limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	nextCursor := any(nil)
	if len(items) > limit {
		items = items[:limit]
		nextCursor = items[len(items)-1]["id"]
	}
	return map[string]any{"items": items, "next_cursor": nextCursor}, nil
}

func (a *API) jobRunDetail(_ http.ResponseWriter, r *http.Request) (any, error) {
	runID, err := parsePositiveID(r.PathValue("id"), "id")
	if err != nil {
		return nil, err
	}
	row := a.store.OLTP.Reader.QueryRowContext(context.Background(),
		`SELECT r.id, r.job_id, r.prompt_revision_id, r.session_id, r.account_id,
		        r.strategy_change_seq, r.strategy_snapshot_hash, r.target_date,
		        r.trigger_kind, r.scheduled_for, r.status, r.attempt_count, r.next_retry_at,
		        r.log, r.artifacts, r.data_gaps, r.result_md, r.started_at, r.finished_at,
		        r.created_at, r.run_snapshot, r.dispatch_scope, r.dispatch_no,
		        r.side_effect_policy, r.scope_key, COALESCE(r.formal,0)
		   FROM job_run r WHERE r.id = ?`, runID,
	)
	var id, jobID int64
	var promptRevisionID, sessionID, accountID, strategySeq, dispatchNo sql.NullInt64
	var strategyHash, targetDate, triggerKind, status, createdAt, scopeKey sql.NullString
	var scheduledFor, nextRetry, startedAt, finishedAt sql.NullString
	var logText, artifactsText, dataGapsText, resultMD, runSnapshot, dispatchScope, sideEffectPolicy sql.NullString
	var attemptCount sql.NullInt64
	var formal bool
	if err := row.Scan(
		&id, &jobID, &promptRevisionID, &sessionID, &accountID,
		&strategySeq, &strategyHash, &targetDate, &triggerKind, &scheduledFor,
		&status, &attemptCount, &nextRetry, &logText, &artifactsText, &dataGapsText,
		&resultMD, &startedAt, &finishedAt, &createdAt, &runSnapshot,
		&dispatchScope, &dispatchNo, &sideEffectPolicy, &scopeKey, &formal,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound("NOT_FOUND", fmt.Sprintf("作业运行不存在：%d", runID))
		}
		return nil, err
	}
	logValue, err := a.resolveText(logText)
	if err != nil {
		return nil, err
	}
	artifacts, err := a.resolveJSON(artifactsText, []any{})
	if err != nil {
		return nil, err
	}
	dataGaps, err := a.resolveJSON(dataGapsText, []any{})
	if err != nil {
		return nil, err
	}
	resultValue, err := a.resolveText(resultMD)
	if err != nil {
		return nil, err
	}
	snapshotValue, err := a.resolveJSON(runSnapshot, map[string]any{})
	if err != nil {
		return nil, err
	}
	backfillOf := any(nil)
	if object, ok := snapshotValue.(map[string]any); ok {
		backfillOf = object["backfill_of"]
	}
	definition, err := a.findJobByID(context.Background(), jobID)
	if err != nil {
		return nil, err
	}
	if definition == nil {
		return nil, notFound("NOT_FOUND", fmt.Sprintf("作业运行不存在：%d", runID))
	}
	outputs, err := a.listRunOutputs(context.Background(), runID)
	if err != nil {
		return nil, err
	}
	canBackfill := definition.Code != scheduler.ValueResearchJobCode && definition.Code != scheduler.EntryCheckJobCode && scopeKey.Valid && scopeKey.String == "global" && !accountID.Valid &&
		(status.String == "missed" || status.String == "failed" || status.String == "partial") &&
		!snapshotBoolean(snapshotValue, "shadow_product")
	return map[string]any{
		"id": idString(id), "job_id": idString(jobID), "prompt_revision_id": nullIntString(promptRevisionID),
		"session_id": nullIntString(sessionID), "account_id": nullIntString(accountID),
		"strategy_change_seq": nullIntString(strategySeq), "strategy_snapshot_hash": nullString(strategyHash),
		"target_date": targetDate.String, "trigger_kind": triggerKind.String,
		"scheduled_for": nullString(scheduledFor), "status": status.String,
		"attempt_count": attemptCount.Int64, "next_retry_at": nullString(nextRetry),
		"log": logValue, "artifacts": summarizeFactPackForRead(artifacts),
		"data_gaps": dataGaps, "result_md": resultValue,
		"started_at": nullString(startedAt), "finished_at": nullString(finishedAt),
		"created_at": createdAt.String, "dispatch_scope": nullString(dispatchScope),
		"dispatch_no": nullIntValue(dispatchNo), "side_effect_policy": nullString(sideEffectPolicy), "formal": formal,
		"backfill_of": backfillOf, "can_backfill": canBackfill,
		"job": jobBaseView(definition), "outputs": outputs,
	}, nil
}

func (a *API) jobRunTimeline(_ http.ResponseWriter, r *http.Request) (any, error) {
	runID, err := parsePositiveID(r.PathValue("id"), "id")
	if err != nil {
		return nil, err
	}
	var jobID int64
	var jobCode, status, targetDate sql.NullString
	var attemptCount, dispatchNo sql.NullInt64
	var dispatchScope sql.NullString
	err = a.store.OLTP.Reader.QueryRowContext(context.Background(),
		`SELECT r.job_id, d.code, r.status, r.attempt_count, r.target_date, r.dispatch_scope, r.dispatch_no
		   FROM job_run r JOIN job_definition d ON d.id = r.job_id WHERE r.id = ?`, runID,
	).Scan(&jobID, &jobCode, &status, &attemptCount, &targetDate, &dispatchScope, &dispatchNo)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("NOT_FOUND", fmt.Sprintf("作业运行不存在：%d", runID))
	}
	if err != nil {
		return nil, err
	}
	_ = jobID
	query := r.URL.Query()
	cursor := int64(0)
	if value, err := strconv.ParseInt(strings.TrimSpace(query.Get("cursor")), 10, 64); err == nil && value > 0 {
		cursor = value
	}
	limit := int64(100)
	if value, err := strconv.ParseInt(strings.TrimSpace(query.Get("limit")), 10, 64); err == nil && value > 0 {
		limit = value
	}
	if limit > 500 {
		limit = 500
	}
	where := []string{"run_id = ?", "id > ?"}
	args := []any{runID, cursor}
	if values, exists := query["branch_id"]; exists {
		branch := ""
		if len(values) > 0 {
			branch = values[0]
		}
		where = append(where, "COALESCE(branch_id, '') = ?")
		args = append(args, branch)
	}
	if raw := strings.TrimSpace(query.Get("attempt")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil {
			where = append(where, "attempt = ?")
			args = append(args, value)
		}
	}
	args = append(args, limit+1)
	rows, err := a.store.OLTP.Reader.QueryContext(context.Background(),
		`SELECT id, seq, kind, name, status, duration_ms, COALESCE(branch_id, '') AS branch_id,
		        stage, attempt, payload, occurred_at
		   FROM run_timeline_event WHERE `+strings.Join(where, " AND ")+` ORDER BY id LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	events := make([]map[string]any, 0)
	for rows.Next() {
		var eventID, seq int64
		var kind, branchID, occurredAt string
		var name, stage, payload, eventStatus sql.NullString
		var durationMS, attempt sql.NullInt64
		if err := rows.Scan(&eventID, &seq, &kind, &name, &eventStatus, &durationMS, &branchID, &stage, &attempt, &payload, &occurredAt); err != nil {
			rows.Close()
			return nil, err
		}
		payloadValue, err := a.resolveJSON(payload, map[string]any{})
		if err != nil {
			rows.Close()
			return nil, err
		}
		events = append(events, map[string]any{
			"id": idString(eventID), "seq": seq, "kind": kind, "name": nullString(name),
			"status": nullString(eventStatus), "duration_ms": nullIntValue(durationMS),
			"branch_id": branchID, "stage": nullString(stage), "attempt": nullIntValue(attempt),
			"payload": payloadValue, "occurred_at": occurredAt,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	nextCursor := any(nil)
	if int64(len(events)) > limit {
		events = events[:limit]
		lastID, _ := strconv.ParseInt(fmt.Sprint(events[len(events)-1]["id"]), 10, 64)
		nextCursor = lastID
	}
	options, err := a.readTimelineOptions(context.Background(), runID)
	if err != nil {
		return nil, err
	}
	metrics, err := a.readRunMetrics(context.Background(), runID)
	if err != nil {
		return nil, err
	}
	sessionSteps, err := a.readRunSessionSteps(context.Background(), runID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"run_id": idString(runID), "job_code": nullString(jobCode), "status": status.String,
		"attempt_count": attemptCount.Int64, "target_date": targetDate.String,
		"dispatch_scope": nullString(dispatchScope), "dispatch_no": nullIntValue(dispatchNo),
		"events": events, "next_cursor": nextCursor, "options": options, "metrics": metrics,
		"session_steps": sessionSteps,
	}, nil
}

func (a *API) jobOutputs(_ http.ResponseWriter, r *http.Request) (any, error) {
	code := strings.TrimSpace(r.PathValue("code"))
	definition, err := a.findJobByCode(context.Background(), code)
	if err != nil {
		return nil, err
	}
	if definition == nil {
		return nil, notFound("NOT_FOUND", "未知作业 code："+code)
	}
	limit, err := parseLimit(r, 50, 500)
	if err != nil {
		return nil, err
	}
	targetDate := strings.TrimSpace(r.URL.Query().Get("date"))
	if targetDate != "" && !validDate(targetDate) {
		return nil, badRequest("目标日无效")
	}
	return a.listJobOutputs(context.Background(), definition.ID, limit, targetDate)
}

func (a *API) jobOutputDetail(_ http.ResponseWriter, r *http.Request) (any, error) {
	outputID, err := parsePositiveID(r.PathValue("id"), "id")
	if err != nil {
		return nil, err
	}
	output, err := a.getJobOutput(context.Background(), outputID)
	if err != nil {
		return nil, err
	}
	if output == nil {
		return nil, notFound("NOT_FOUND", fmt.Sprintf("任务结果不存在：%d", outputID))
	}
	jobID, _ := strconv.ParseInt(fmt.Sprint(output["job_id"]), 10, 64)
	definition, err := a.findJobByID(context.Background(), jobID)
	if err != nil {
		return nil, err
	}
	if definition != nil {
		output["job"] = jobBaseView(definition)
	}
	return output, nil
}

func (a *API) findJobByCode(ctx context.Context, code string) (*jobDefinition, error) {
	return a.jobByCode(ctx, a.store.OLTP.Reader, code)
}

func (a *API) jobByCode(ctx context.Context, q queryer, code string) (*jobDefinition, error) {
	return a.scanDefinition(q.QueryRowContext(ctx,
		`SELECT id, code, name, cron, job_type, config, enabled, created_at, updated_at,
		        prompt_id, purpose, phase, priority, strategy_code, agent_role, trading_day_only, execution_scope
		   FROM job_definition WHERE code = ?`, code,
	))
}

func (a *API) findJobByID(ctx context.Context, id int64) (*jobDefinition, error) {
	return a.scanDefinition(a.store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT id, code, name, cron, job_type, config, enabled, created_at, updated_at,
		        prompt_id, purpose, phase, priority, strategy_code, agent_role, trading_day_only, execution_scope
		   FROM job_definition WHERE id = ?`, id,
	))
}

func (a *API) scanDefinition(row rowScanner) (*jobDefinition, error) {
	var definition jobDefinition
	var code, name, cron, jobType, createdAt, updatedAt sql.NullString
	var config, promptID, purpose, phase, strategyCode, agentRole, executionScope sql.NullString
	var enabled, tradingDayOnly, priority sql.NullInt64
	err := row.Scan(
		&definition.ID, &code, &name, &cron, &jobType,
		&config, &enabled, &createdAt, &updatedAt, &promptID,
		&purpose, &phase, &priority, &strategyCode, &agentRole, &tradingDayOnly, &executionScope,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	configValue, err := a.resolveJSON(config, map[string]any{})
	if err != nil {
		return nil, err
	}
	if object, ok := configValue.(map[string]any); ok && object["retired"] == true {
		return nil, nil
	}
	resolveString := func(value sql.NullString) (string, error) {
		if !value.Valid {
			return "", nil
		}
		return a.resolveRequiredText(value.String)
	}
	resolveAny := func(value sql.NullString) (any, error) {
		if !value.Valid {
			return nil, nil
		}
		return a.resolveRequiredText(value.String)
	}
	if definition.Code, err = resolveString(code); err != nil {
		return nil, err
	}
	if definition.Name, err = resolveString(name); err != nil {
		return nil, err
	}
	if definition.Cron, err = resolveString(cron); err != nil {
		return nil, err
	}
	if definition.JobType, err = resolveString(jobType); err != nil {
		return nil, err
	}
	definition.CreatedAt = createdAt.String
	definition.UpdatedAt = updatedAt.String
	definition.Config = configValue
	definition.storedConfig = config
	definition.Enabled = enabled.Valid && enabled.Int64 != 0
	definition.TradingDayOnly = tradingDayOnly.Valid && tradingDayOnly.Int64 != 0
	definition.PromptID = nullString(promptID)
	if definition.Purpose, err = resolveAny(purpose); err != nil {
		return nil, err
	}
	if definition.independentValue() {
		definition.Purpose = valuePurpose
	}
	if definition.Phase, err = resolveAny(phase); err != nil {
		return nil, err
	}
	definition.Priority = nullIntValue(priority)
	if definition.StrategyCode, err = resolveAny(strategyCode); err != nil {
		return nil, err
	}
	if definition.AgentRole, err = resolveAny(agentRole); err != nil {
		return nil, err
	}
	if definition.ExecutionScope, err = resolveString(executionScope); err != nil {
		return nil, err
	}
	if definition.ExecutionScope == "" {
		definition.ExecutionScope = "global"
	}
	return &definition, nil
}

func (a *API) listJobDefinitions(ctx context.Context, includeRetired bool) ([]jobDefinition, error) {
	// Definitions only ever exist for schedulable tasks: manual-only realtime
	// tasks are served from the catalog with synthetic definitions instead.
	rows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT id, code, name, cron, job_type, config, enabled, created_at, updated_at,
		        prompt_id, purpose, phase, priority, strategy_code, agent_role, trading_day_only, execution_scope
		   FROM job_definition ORDER BY priority IS NULL, priority, code`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]jobDefinition, 0)
	for rows.Next() {
		definition, err := a.scanDefinition(rows)
		if err != nil {
			return nil, err
		}
		if definition == nil {
			if !includeRetired {
				continue
			}
			continue
		}
		out = append(out, *definition)
	}
	return out, rows.Err()
}

func jobBaseView(definition *jobDefinition) map[string]any {
	return map[string]any{
		"id": idString(definition.ID), "code": definition.Code, "name": definition.Name,
		"cron": definition.Cron, "job_type": definition.JobType, "config": definition.Config,
		"prompt_id": definition.PromptID, "model_id": nil, "purpose": definition.Purpose,
		"phase": definition.Phase, "priority": definition.Priority,
		"strategy_code": definition.StrategyCode, "agent_role": definition.AgentRole,
		"trading_day_only": definition.TradingDayOnly, "execution_scope": definition.ExecutionScope,
		"enabled": definition.Enabled, "created_at": definition.CreatedAt, "updated_at": definition.UpdatedAt,
	}
}

func (a *API) enrichedJobView(ctx context.Context, definition jobDefinition) (map[string]any, error) {
	view := jobBaseView(&definition)
	var latest any
	var err error
	if definition.JobType == "datasource" {
		latest, err = a.latestDataRunSummary(ctx, definition.Code)
	} else {
		latest, err = a.latestRunSummary(ctx, definition.ID)
	}
	if err != nil {
		return nil, err
	}
	view["latest_run"] = latest
	nextRun, upcoming := []any{}, []any{}
	if definition.Enabled {
		var times []time.Time
		if definition.independentValue() {
			plan, planErr := scheduler.ValuePlanAt(ctx, a.store, time.Now())
			if planErr != nil {
				return nil, planErr
			}
			days := []string{plan.NextDay}
			if plan.State == "upcoming" && plan.Day >= plan.EffectiveDay {
				days = append([]string{plan.Day}, days...)
			}
			for _, day := range days {
				if day != "" {
					at, err := time.ParseInLocation("2006-01-02 15:04", day+" "+plan.Time, shanghaiLocation())
					if err != nil {
						return nil, err
					}
					times = append(times, at)
				}
			}
		} else if definition.Code == scheduler.EntryCheckJobCode {
			times, err = a.nextEntryChecks(ctx, time.Now())
		} else {
			times, err = nextCronTimes(definition.Cron, 3, time.Now())
		}
		if err == nil {
			for _, item := range times {
				upcoming = append(upcoming, item.UTC().Format(time.RFC3339Nano))
			}
			if len(times) > 0 {
				nextRun = []any{times[0].UTC().Format(time.RFC3339Nano)}
			}
		}
	}
	var nextRunValue any = nil
	if len(nextRun) > 0 {
		nextRunValue = nextRun[0]
	}
	view["next_run"] = nextRunValue
	view["upcoming"] = upcoming
	view["schedule_text"] = describeCron(definition.Cron, definition.TradingDayOnly, definition.JobType)
	if definition.independentValue() {
		view["schedule_text"] = "交易日 11:40（北京时间，仅执行到期流派）"
	}
	view["group"] = jobGroup(definition.JobType)
	fallbackGroup := "agent"
	if definition.JobType == "datasource" {
		fallbackGroup = "data"
	} else if definition.JobType == "worker" {
		fallbackGroup = "ops"
	}
	view["task_group"] = definition.taskGroup(scheduledTaskSpec{Group: fallbackGroup})
	view["unsupported"] = false
	if spec, ok := scheduledTaskByCode[definition.Code]; ok {
		if definition.manualOnly() {
			view["schedule_text"] = "手动触发（无定时）"
			view["next_run"] = nil
			view["upcoming"] = []any{}
		}
		view["task_group"] = definition.taskGroup(spec)
		view["group"] = spec.Group
		view["category"] = spec.Category
		view["deadline"] = nilIfEmpty(spec.Deadline)
		view["expected_by"] = nilIfEmpty(spec.ExpectedBy)
		view["registered"] = true
		wired := true
		if a.hooks.HasHandler != nil {
			wired = a.hooks.HasHandler(definition.Code)
		}
		if wired {
			view["executor"] = "ready"
			executorState := "wired"
			if latestRun, ok := latest.(map[string]any); ok && latestRun["status"] != nil && latestRun["status"] != "success" {
				executorState = "wired_unverified"
			}
			view["executor_state"] = executorState
		} else {
			view["executor"] = "unwired"
			view["executor_state"] = "unwired"
		}
		view["historical_run"] = spec.HistoricalRun
		view["manual_only"] = definition.manualOnly()
		view["run_capability"] = runCapability(spec)
		requires := spec.Requires
		if requires == nil {
			requires = []string{}
		}
		view["requires"] = requires
		view["legacy_code"] = nilIfEmpty(spec.LegacyCode)
		view["legacy_enabled"] = spec.LegacyEnabled
		dependsOn := []any{}
		depsReady := true
		depGaps := []any{}
		if a.hooks.CheckDeps != nil {
			ready, deps, gaps := a.hooks.CheckDeps(ctx, definition.Code, time.Now().In(shanghaiLocation()).Format("2006-01-02"))
			depsReady = ready
			for _, d := range deps {
				dependsOn = append(dependsOn, d)
			}
			for _, g := range gaps {
				depGaps = append(depGaps, g)
			}
		}
		view["depends_on"] = dependsOn
		view["dependencies_ready"] = depsReady
		view["dependency_gaps"] = depGaps
		view["congestion_note"] = nil
		view["plan_is_estimate"] = false
	} else {
		view["unsupported"] = true
	}
	return view, nil
}

func jobGroup(jobType string) string {
	switch jobType {
	case "analysis":
		return "agent"
	case "worker":
		return "ops"
	default:
		return "data"
	}
}

func runCapability(spec scheduledTaskSpec) string {
	if len(spec.Requires) > 0 {
		return spec.Requires[0]
	}
	if spec.JobType == "datasource" {
		return "collect"
	}
	return "plan"
}

// latestDataRunSummary reports the newest data_job_run of a datasource task.
func (a *API) latestDataRunSummary(ctx context.Context, jobCode string) (any, error) {
	var id int64
	var targetDate, status, scheduledFor, startedAt, finishedAt sql.NullString
	var attemptCount sql.NullInt64
	err := a.store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT id, target_date, status, attempt_count, scheduled_for, started_at, finished_at
		   FROM data_job_run WHERE job_code = ? ORDER BY id DESC LIMIT 1`, jobCode,
	).Scan(&id, &targetDate, &status, &attemptCount, &scheduledFor, &startedAt, &finishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"id": idString(id), "target_date": targetDate.String, "status": status.String,
		"attempt_count": attemptCount.Int64, "scheduled_for": nullString(scheduledFor),
		"started_at": nullString(startedAt), "finished_at": nullString(finishedAt), "data_gaps": []any{},
	}, nil
}

func (a *API) latestRunSummary(ctx context.Context, jobID int64) (any, error) {
	rows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT id, target_date, status, attempt_count, scheduled_for, started_at, finished_at, data_gaps, run_snapshot
		   FROM job_run WHERE job_id = ? AND COALESCE(scope_key,'') NOT IN ('trend_shadow','market_shadow','chip_shadow','relay_shadow') ORDER BY created_at DESC, id DESC`, jobID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var targetDate, status sql.NullString
		var attemptCount sql.NullInt64
		var scheduledFor, startedAt, finishedAt, dataGaps, runSnapshot sql.NullString
		if err := rows.Scan(&id, &targetDate, &status, &attemptCount, &scheduledFor, &startedAt, &finishedAt, &dataGaps, &runSnapshot); err != nil {
			return nil, err
		}
		snapshot, err := a.resolveJSON(runSnapshot, map[string]any{})
		if err != nil {
			return nil, err
		}
		if snapshotBoolean(snapshot, "shadow_product") {
			continue
		}
		gaps, err := a.resolveJSON(dataGaps, []any{})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"id": idString(id), "target_date": targetDate.String, "status": status.String,
			"attempt_count": attemptCount.Int64, "scheduled_for": nullString(scheduledFor),
			"started_at": nullString(startedAt), "finished_at": nullString(finishedAt), "data_gaps": gaps,
		}, nil
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, nil
}

func (a *API) listJobRuns(ctx context.Context, definition *jobDefinition, limit int, targetDate string) ([]map[string]any, error) {
	rows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT id, target_date, trigger_kind, scheduled_for, status, attempt_count, next_retry_at,
		        log, started_at, finished_at, created_at, run_snapshot,
		        (scope_key = 'global' AND account_id IS NULL AND status IN ('missed','failed','partial')) AS can_backfill
		   FROM job_run
		  WHERE job_id = ? AND (? = '' OR target_date = ?) AND COALESCE(scope_key,'') NOT IN ('trend_shadow','market_shadow','chip_shadow','relay_shadow')
		  ORDER BY COALESCE(started_at, scheduled_for, created_at) DESC, id DESC`,
		definition.ID, targetDate, targetDate,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		var id int64
		var targetDateValue, triggerKind, status, createdAt sql.NullString
		var scheduledFor, nextRetry, logText, startedAt, finishedAt, runSnapshot sql.NullString
		var attemptCount, canBackfill sql.NullInt64
		if err := rows.Scan(
			&id, &targetDateValue, &triggerKind, &scheduledFor, &status, &attemptCount,
			&nextRetry, &logText, &startedAt, &finishedAt, &createdAt, &runSnapshot, &canBackfill,
		); err != nil {
			return nil, err
		}
		snapshot, err := a.resolveJSON(runSnapshot, map[string]any{})
		if err != nil {
			return nil, err
		}
		if snapshotBoolean(snapshot, "shadow_product") {
			continue
		}
		backfillOf := any(nil)
		if object, ok := snapshot.(map[string]any); ok {
			backfillOf = object["backfill_of"]
		}
		logValue, err := a.resolveText(logText)
		if err != nil {
			return nil, err
		}
		if logString, ok := logValue.(string); ok && len([]rune(logString)) > 500 {
			logValue = truncateRunes(logString, 500)
		}
		out = append(out, map[string]any{
			"id": idString(id), "target_date": targetDateValue.String, "trigger_kind": triggerKind.String,
			"scheduled_for": nullString(scheduledFor), "status": status.String,
			"attempt_count": attemptCount.Int64, "next_retry_at": nullString(nextRetry),
			"log": logValue, "started_at": nullString(startedAt), "finished_at": nullString(finishedAt),
			"created_at": createdAt.String, "backfill_of": backfillOf,
			"can_backfill": definition.Code != scheduler.ValueResearchJobCode && definition.Code != scheduler.EntryCheckJobCode && canBackfill.Valid && canBackfill.Int64 != 0,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func (a *API) listRunOutputs(ctx context.Context, runID int64) ([]map[string]any, error) {
	rows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT id, job_id, run_id, session_id, account_id, output_type, target_date,
		        markdown, sha256, status, source, supersedes_output_id, strategy_change_seq,
		        strategy_snapshot_hash, created_at
		   FROM job_run_output WHERE run_id = ? ORDER BY id DESC`, runID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		item, err := a.scanOutput(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (a *API) listJobOutputs(ctx context.Context, jobID int64, limit int, targetDate string) ([]map[string]any, error) {
	rows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT id, job_id, run_id, session_id, account_id, output_type, target_date,
		        markdown, sha256, status, source, supersedes_output_id, strategy_change_seq,
		        strategy_snapshot_hash, created_at
		   FROM job_run_output
		  WHERE job_id = ? AND (? = '' OR target_date = ?)
		  ORDER BY target_date DESC, id DESC LIMIT ?`,
		jobID, targetDate, targetDate, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		item, err := a.scanOutput(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (a *API) getJobOutput(ctx context.Context, outputID int64) (map[string]any, error) {
	row := a.store.OLTP.Reader.QueryRowContext(ctx,
		`SELECT id, job_id, run_id, session_id, account_id, output_type, target_date,
		        markdown, sha256, status, source, supersedes_output_id, strategy_change_seq,
		        strategy_snapshot_hash, created_at
		   FROM job_run_output WHERE id = ?`, outputID,
	)
	item, err := a.scanOutput(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return item, nil
}

func (a *API) scanOutput(row rowScanner) (map[string]any, error) {
	var id, jobID int64
	var runID, sessionID, accountID, supersedesID, strategySeq sql.NullInt64
	var outputType, targetDate, markdown, sha, status, source, strategyHash, createdAt sql.NullString
	if err := row.Scan(
		&id, &jobID, &runID, &sessionID, &accountID, &outputType, &targetDate,
		&markdown, &sha, &status, &source, &supersedesID, &strategySeq,
		&strategyHash, &createdAt,
	); err != nil {
		return nil, err
	}
	markdownValue, err := a.resolveText(markdown)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"id": idString(id), "job_id": idString(jobID), "run_id": nullIntString(runID),
		"session_id": nullIntString(sessionID), "account_id": nullIntString(accountID),
		"output_type": outputType.String, "target_date": targetDate.String,
		"markdown": markdownValue, "sha256": sha.String, "status": status.String,
		"source": source.String, "supersedes_output_id": nullIntString(supersedesID),
		"strategy_change_seq": nullIntString(strategySeq), "strategy_snapshot_hash": nullString(strategyHash),
		"created_at": createdAt.String,
	}, nil
}

func (a *API) readTaskAgents(ctx context.Context, code string) (map[string]any, error) {
	spec, ok := scheduledTaskByCode[code]
	if !ok {
		return nil, notFound("TASK_NOT_FOUND", fmt.Sprintf("任务 %s 不在任务目录里", code))
	}
	definition, err := a.findJobByCode(ctx, code)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	if definition != nil && (code != scheduler.ValueResearchJobCode || definition.independentValue()) {
		config, _ := definition.Config.(map[string]any)
		ids = stringSliceFromConfig(config, "agents")
	}
	agents, err := a.agentSummaries(ctx, ids)
	if err != nil {
		return nil, err
	}
	main, err := a.mainAgentStatus(ctx)
	if err != nil {
		return nil, err
	}
	mainID := any(nil)
	if agent, _ := main["agent"].(*agentView); agent != nil {
		mainID = agent.ID
	}
	ownerRule := any(nil)
	managePath := any(nil)
	if owner, exists := ownerResolvedTasks[code]; exists {
		ownerRule = "关注池按来源责任 Agent、自选按标的配置复核 Agent，任务级统一绑定不生效"
		managePath = owner.ManagePath
	}
	if code == scheduler.ValueResearchJobCode && !definition.independentValue() {
		ownerRule = valueOwnerRule
		managePath = "/tasks"
	}
	warnings, err := a.submitWarnings(ctx, code, ids)
	if err != nil {
		return nil, err
	}
	view := map[string]any{
		"code": code, "category": spec.Category, "agent_ids": ids, "agents": agents,
		"main_agent_id": mainID, "owner_resolved": ownerRule != nil,
		"owner_rule": ownerRule, "manage_path": managePath, "warnings": warnings,
	}
	if definition != nil {
		view["updated_at"] = definition.UpdatedAt
	}
	eligible, err := a.eligibleJobAgents(ctx, a.store.OLTP.Reader, code)
	if err != nil {
		return nil, err
	}
	if eligible != nil {
		view["value_independent"] = true
		view["eligible_agent_ids"] = eligible
	}
	return view, nil
}

func (a *API) agentSummaries(ctx context.Context, ids []string) ([]map[string]any, error) {
	if len(ids) == 0 {
		return []map[string]any{}, nil
	}
	out := make([]map[string]any, 0, len(ids))
	for _, idText := range ids {
		id, err := parsePositiveID(idText, "agent id")
		if err != nil {
			continue
		}
		agent, err := a.getAgent(ctx, id, false)
		if err != nil {
			continue
		}
		versionNo := any(nil)
		modelKey := any(nil)
		if agent.Current != nil {
			versionNo = agent.Current.VersionNo
			modelKey = agent.Current.ModelKey
		}
		out = append(out, map[string]any{
			"id": agent.ID, "name": agent.Name, "status": agent.Status,
			"version_no": versionNo, "model_key": modelKey,
		})
	}
	return out, nil
}

func (a *API) submitWarnings(ctx context.Context, code string, ids []string) ([]string, error) {
	required := map[string][]string{
		"market_news_preopen":          {"submit_market_news"},
		"market_postclose_review":      {"submit_market_conclusion"},
		"market_postclose_expectation": {"submit_market_commentary", "submit_market_conclusion"},
		"market_preopen_adjust":        {"submit_market_conclusion"},
		"workbench_sector_analysis":    {"submit_sector_selection"},
	}[code]
	if len(required) == 0 || len(ids) == 0 {
		return []string{}, nil
	}
	labels := map[string]string{
		"submit_market_conclusion": "提交大盘结论", "submit_market_commentary": "提交盘面解读",
		"submit_market_news": "提交盘前消息", "submit_sector_selection": "提交板块结论",
	}
	out := make([]string, 0)
	for _, idText := range ids {
		id, err := parsePositiveID(idText, "agent id")
		if err != nil {
			continue
		}
		agent, err := a.getAgent(ctx, id, false)
		if err != nil {
			continue
		}
		if agent.Current == nil {
			continue
		}
		for _, tool := range required {
			if containsString(agent.Current.Tools, tool) {
				continue
			}
			out = append(out, fmt.Sprintf("%s 未授权「%s」，该分支运行后无法提交结论；请到 Agent 管理补授。", agent.Name, labels[tool]))
		}
	}
	return out, nil
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (a *API) readTimelineOptions(ctx context.Context, runID int64) (map[string]any, error) {
	branchRows, err := a.store.OLTP.Reader.QueryContext(ctx,
		"SELECT DISTINCT COALESCE(branch_id, '') FROM run_timeline_event WHERE run_id = ? ORDER BY 1", runID,
	)
	if err != nil {
		return nil, err
	}
	branches := []string{}
	for branchRows.Next() {
		var value string
		if err := branchRows.Scan(&value); err != nil {
			branchRows.Close()
			return nil, err
		}
		branches = append(branches, value)
	}
	branchRows.Close()
	attemptRows, err := a.store.OLTP.Reader.QueryContext(ctx,
		"SELECT DISTINCT attempt FROM run_timeline_event WHERE run_id = ? ORDER BY 1", runID,
	)
	if err != nil {
		return nil, err
	}
	attempts := []int64{}
	for attemptRows.Next() {
		var value sql.NullInt64
		if err := attemptRows.Scan(&value); err != nil {
			attemptRows.Close()
			return nil, err
		}
		attempts = append(attempts, value.Int64)
	}
	attemptRows.Close()
	hasUnmetered := false
	for _, attempt := range attempts {
		var count int64
		err := a.store.OLTP.Reader.QueryRowContext(ctx,
			"SELECT count(*) FROM agent_run_metric WHERE run_key LIKE ? AND run_key LIKE ?",
			fmt.Sprintf("job_run:%d:%%", runID), fmt.Sprintf("%%:%d", attempt),
		).Scan(&count)
		if err != nil {
			return nil, err
		}
		if count == 0 {
			hasUnmetered = true
			break
		}
	}
	return map[string]any{"branches": branches, "attempts": attempts, "has_unmetered": hasUnmetered}, nil
}

func (a *API) readRunMetrics(ctx context.Context, runID int64) (map[string]any, error) {
	rows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT m.run_key, m.status, m.input_tokens, m.output_tokens, m.cache_read_tokens,
		        m.cache_write_tokens, m.reasoning_tokens, m.total_ms,
		        (SELECT count(*) FROM agent_tool_metric t WHERE t.run_metric_id = m.id) AS tool_calls
		   FROM agent_run_metric m WHERE m.run_key LIKE ? ORDER BY m.id`,
		fmt.Sprintf("job_run:%d:%%", runID),
	)
	if err != nil {
		return nil, err
	}
	type metricRow struct {
		runKey, status                                           string
		input, output, cacheRead, cacheWrite, reasoning, totalMS sql.NullInt64
		toolCalls                                                int64
	}
	items := make([]metricRow, 0)
	for rows.Next() {
		var item metricRow
		var status, runKey sql.NullString
		if err := rows.Scan(&runKey, &status, &item.input, &item.output, &item.cacheRead, &item.cacheWrite, &item.reasoning, &item.totalMS, &item.toolCalls); err != nil {
			rows.Close()
			return nil, err
		}
		item.runKey = runKey.String
		item.status = status.String
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	attempts := make([]map[string]any, 0, len(items))
	sum := func(field func(metricRow) sql.NullInt64) any {
		var total int64
		anyValue := false
		for _, item := range items {
			value := field(item)
			if value.Valid {
				total += value.Int64
				anyValue = true
			}
		}
		if !anyValue {
			return nil
		}
		return total
	}
	toolCalls := int64(0)
	for _, item := range items {
		toolCalls += item.toolCalls
		attempts = append(attempts, map[string]any{
			"run_key": item.runKey, "status": item.status,
			"input_tokens": nullIntValue(item.input), "output_tokens": nullIntValue(item.output),
			"cache_read_tokens": nullIntValue(item.cacheRead), "cache_write_tokens": nullIntValue(item.cacheWrite),
			"reasoning_tokens": nullIntValue(item.reasoning), "total_ms": nullIntValue(item.totalMS),
			"tool_calls": item.toolCalls,
		})
	}
	byBranch := make([]map[string]any, 0)
	branchIndex := map[string]int{}
	var modelCalls, meteredCalls, eventMetered int64
	var eventInput, eventOutput float64
	// Track both model event dialects, alongside metered per-attempt accounting,
	// without counting a completion twice.
	callRows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT COALESCE(branch_id, ''), COALESCE(attempt, 0), payload
		   FROM run_timeline_event WHERE run_id = ? AND kind IN ('model', 'model_call') ORDER BY id`, runID,
	)
	if err != nil {
		return nil, err
	}
	for callRows.Next() {
		var branch string
		var attempt sql.NullInt64
		var payload sql.NullString
		if err := callRows.Scan(&branch, &attempt, &payload); err != nil {
			callRows.Close()
			return nil, err
		}
		payloadValue, err := a.resolveJSON(payload, map[string]any{})
		if err != nil {
			callRows.Close()
			return nil, err
		}
		object, _ := payloadValue.(map[string]any)
		metered := false
		if value, ok := numberValue(object["input_tokens"]); ok {
			eventInput += value
			metered = true
		} else if value, ok := numberValue(object["prompt_tokens"]); ok {
			eventInput += value
			metered = true
		}
		if value, ok := numberValue(object["output_tokens"]); ok {
			eventOutput += value
			metered = true
		} else if value, ok := numberValue(object["completion_tokens"]); ok {
			eventOutput += value
			metered = true
		}
		// Only per-call usage is covered by this event-based fallback. Do not
		// promote a larger aggregate to imply every call was metered.
		key := fmt.Sprintf("%s#%d", branch, attempt.Int64)
		index, exists := branchIndex[key]
		if !exists {
			index = len(byBranch)
			branchIndex[key] = index
			byBranch = append(byBranch, map[string]any{
				"branch_id": branch, "attempt": attempt.Int64,
				"model_calls": int64(0), "metered_calls": int64(0), "unknown_calls": int64(0),
			})
		}
		entry := byBranch[index]
		calls := entry["model_calls"].(int64) + 1
		meteredCount := entry["metered_calls"].(int64)
		if metered {
			meteredCount++
			eventMetered++
		}
		entry["model_calls"] = calls
		entry["metered_calls"] = meteredCount
		entry["unknown_calls"] = calls - meteredCount
	}
	if err := callRows.Err(); err != nil {
		callRows.Close()
		return nil, err
	}
	callRows.Close()
	hasEvents := len(byBranch) > 0
	// One logical turn may spend multiple physical requests. Prefer the ledger
	// for that attempt, retaining legacy events for attempts without a ledger.
	physical := map[string]bool{}
	for _, item := range items {
		i := strings.LastIndex(item.runKey, ":turn:")
		if i < 0 {
			continue
		}
		branch := strings.TrimPrefix(strings.TrimPrefix(item.runKey[:i], fmt.Sprintf("job_run:%d", runID)), ":")
		_, number, ok := strings.Cut(item.runKey[i+6:], ":")
		attempt, err := strconv.ParseInt(number, 10, 64)
		if !ok || err != nil || attempt <= 0 {
			continue
		}
		key := fmt.Sprintf("%s#%d", branch, attempt)
		if !physical[key] {
			entry := map[string]any{"branch_id": branch, "attempt": attempt, "model_calls": int64(0), "metered_calls": int64(0), "unknown_calls": int64(0)}
			if idx, exists := branchIndex[key]; exists {
				byBranch[idx] = entry
			} else {
				branchIndex[key] = len(byBranch)
				byBranch = append(byBranch, entry)
			}
			physical[key] = true
		}
		entry := byBranch[branchIndex[key]]
		entry["model_calls"] = entry["model_calls"].(int64) + 1
		field := "unknown_calls"
		if item.input.Valid || item.output.Valid {
			field = "metered_calls"
		}
		entry[field] = entry[field].(int64) + 1
	}
	modelCalls, meteredCalls = 0, 0
	for _, entry := range byBranch {
		modelCalls += entry["model_calls"].(int64)
		meteredCalls += entry["metered_calls"].(int64)
	}
	metricInput := sum(func(item metricRow) sql.NullInt64 { return item.input })
	metricOutput := sum(func(item metricRow) sql.NullInt64 { return item.output })
	if len(items) > 0 && modelCalls == 0 {
		// New per-request accounts may not have a separate legacy call event.
		// These native counts are already the per-call coverage, not estimates.
		processed := map[string]bool{}
		for _, item := range items {
			if processed[item.runKey] && !strings.Contains(item.runKey, ":turn:") {
				continue
			}
			processed[item.runKey] = true
			metered := item.input.Valid || item.output.Valid
			if metered {
				meteredCalls++
			}
			modelCalls++
			branch := map[string]any{
				"branch_id": "", "attempt": 0, "model_calls": int64(1),
				"metered_calls": int64(0), "unknown_calls": int64(1),
			}
			if metered {
				branch["metered_calls"], branch["unknown_calls"] = int64(1), int64(0)
			}
			byBranch = append(byBranch, branch)
		}
	}
	source := "none"
	if metricInput != nil || metricOutput != nil {
		source = "metric_rows"
	} else if eventMetered > 0 {
		source = "model_events"
	}
	totalInput, totalOutput := metricInput, metricOutput
	if source == "model_events" {
		if eventMetered > 0 {
			totalInput = int64(eventInput + 0.5)
		}
		if eventMetered > 0 {
			totalOutput = int64(eventOutput + 0.5)
		}
	}
	if source == "metric_rows" && hasEvents {
		source = "metric_rows_and_model_events"
		if metricInput == nil && eventMetered > 0 {
			totalInput = int64(eventInput + 0.5)
		}
		if metricOutput == nil && eventMetered > 0 {
			totalOutput = int64(eventOutput + 0.5)
		}
	}
	// In mock or older records there may be no attempts or aggregate usage; the
	// event kind may be prefixed
	unmeteredBranches := []string{}
	if len(items) == 0 && modelCalls > 0 {
		for _, item := range byBranch {
			branch, _ := item["branch_id"].(string)
			if branch == "" {
				branch = "-"
			}
			unmeteredBranches = append(unmeteredBranches, fmt.Sprintf("%s#%d", branch, item["attempt"]))
		}
	}
	toolBreakdown := make([]map[string]any, 0)
	toolRows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT t.tool_name,
		        count(*) AS calls,
		        sum(CASE WHEN t.status = 'success' THEN 1 ELSE 0 END) AS ok_calls,
		        sum(CASE WHEN t.status != 'success' THEN 1 ELSE 0 END) AS fail_calls,
		        COALESCE(sum(t.duration_ms), 0) AS total_ms,
		        COALESCE(sum(t.result_bytes), 0) AS result_bytes
		   FROM agent_tool_metric t
		   JOIN agent_run_metric m ON m.id = t.run_metric_id
		  WHERE m.run_key LIKE ?
		  GROUP BY t.tool_name
		  ORDER BY calls DESC, t.tool_name ASC`,
		fmt.Sprintf("job_run:%d:%%", runID),
	)
	if err != nil {
		return nil, err
	}
	for toolRows.Next() {
		var name string
		var calls, okCalls, failCalls, totalMS, resultBytes int64
		if err := toolRows.Scan(&name, &calls, &okCalls, &failCalls, &totalMS, &resultBytes); err != nil {
			toolRows.Close()
			return nil, err
		}
		toolBreakdown = append(toolBreakdown, map[string]any{
			"tool_name": name, "calls": calls, "success_calls": okCalls,
			"failed_calls": failCalls, "total_ms": totalMS, "result_bytes": resultBytes,
		})
	}
	if err := toolRows.Err(); err != nil {
		toolRows.Close()
		return nil, err
	}
	toolRows.Close()
	return map[string]any{
		"attempts": attempts,
		"tools":    toolBreakdown,
		"coverage": map[string]any{
			"model_calls": modelCalls, "metered_calls": meteredCalls,
			"unknown_calls":      modelCalls - meteredCalls,
			"partial":            meteredCalls > 0 && modelCalls > meteredCalls,
			"unmetered_branches": unmeteredBranches, "by_branch": byBranch,
		},
		"totals": map[string]any{
			"source":             source,
			"input_tokens":       totalInput,
			"output_tokens":      totalOutput,
			"cache_read_tokens":  sum(func(item metricRow) sql.NullInt64 { return item.cacheRead }),
			"cache_write_tokens": sum(func(item metricRow) sql.NullInt64 { return item.cacheWrite }),
			"reasoning_tokens":   sum(func(item metricRow) sql.NullInt64 { return item.reasoning }),
			"tool_calls":         toolCalls, "metered_attempts": len(items),
			"model_calls": modelCalls, "unknown_calls": modelCalls - meteredCalls,
		},
	}, nil
}

func runKeyBranch(runID int64, key string) string {
	prefix := fmt.Sprintf("job_run:%d:", runID)
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok {
		return ""
	}
	if idx := strings.Index(rest, ":turn:"); idx >= 0 {
		return rest[:idx]
	}
	return rest
}

func compactJSONPreview(raw string, maxChars int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return ""
	}
	runes := []rune(trimmed)
	if len(runes) <= maxChars {
		return trimmed
	}
	return string(runes[:maxChars]) + "…"
}

func (a *API) readRunSessionSteps(ctx context.Context, runID int64) ([]map[string]any, error) {
	pattern := fmt.Sprintf("job_run:%d:%%", runID)
	mRows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT id, run_key, status, input_tokens, output_tokens, total_ms
		   FROM agent_run_metric WHERE run_key LIKE ? ORDER BY id ASC`, pattern)
	if err != nil {
		return nil, err
	}
	type turnData struct {
		id       int64
		branch   string
		runKey   string
		status   string
		inTok    any
		outTok   any
		totalMS  any
		tools    []map[string]any
	}
	turns := make([]*turnData, 0)
	byMetricID := map[int64]*turnData{}
	for mRows.Next() {
		var id int64
		var runKey, status sql.NullString
		var inTok, outTok, totalMS sql.NullInt64
		if err := mRows.Scan(&id, &runKey, &status, &inTok, &outTok, &totalMS); err != nil {
			mRows.Close()
			return nil, err
		}
		td := &turnData{
			id:      id,
			branch:  runKeyBranch(runID, runKey.String),
			runKey:  runKey.String,
			status:  status.String,
			inTok:   nullIntValue(inTok),
			outTok:  nullIntValue(outTok),
			totalMS: nullIntValue(totalMS),
			tools:   []map[string]any{},
		}
		turns = append(turns, td)
		byMetricID[id] = td
	}
	if err := mRows.Err(); err != nil {
		mRows.Close()
		return nil, err
	}
	mRows.Close()
	if len(turns) == 0 {
		return []map[string]any{}, nil
	}

	// Load bounded public evidence summaries keyed by (branch_id, tool_name) in order.
	type evSummary struct {
		req  string
		gaps []string
	}
	evQueue := map[[2]string][]evSummary{}
	eRows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT COALESCE(branch_id, ''), tool_name, COALESCE(request_json, ''), COALESCE(gaps_json, '')
		   FROM agent_tool_evidence WHERE run_id = ? ORDER BY id ASC`, runID)
	if err == nil {
		for eRows.Next() {
			var b, toolName, reqJSON, gapsJSON string
			if eRows.Scan(&b, &toolName, &reqJSON, &gapsJSON) == nil {
				var gaps []string
				_ = json.Unmarshal([]byte(gapsJSON), &gaps)
				if len(gaps) > 3 {
					gaps = gaps[:3]
				}
				key := [2]string{b, toolName}
				evQueue[key] = append(evQueue[key], evSummary{
					req:  compactJSONPreview(reqJSON, 140),
					gaps: gaps,
				})
			}
		}
		eRows.Close()
	}

	tRows, err := a.store.OLTP.Reader.QueryContext(ctx,
		`SELECT t.run_metric_id, t.sequence_no, t.tool_name, t.status, t.duration_ms, t.args_bytes, t.result_bytes, COALESCE(t.started_at, '')
		   FROM agent_tool_metric t
		   JOIN agent_run_metric m ON m.id = t.run_metric_id
		  WHERE m.run_key LIKE ?
		  ORDER BY t.run_metric_id ASC, t.sequence_no ASC, t.id ASC`, pattern)
	if err != nil {
		return nil, err
	}
	for tRows.Next() {
		var metricID int64
		var seq, durMS, argsBytes, resultBytes int64
		var toolName, status, startedAt string
		if err := tRows.Scan(&metricID, &seq, &toolName, &status, &durMS, &argsBytes, &resultBytes, &startedAt); err != nil {
			tRows.Close()
			return nil, err
		}
		td := byMetricID[metricID]
		if td == nil {
			continue
		}
		entry := map[string]any{
			"seq":          seq,
			"tool_name":    toolName,
			"status":       status,
			"duration_ms":  durMS,
			"args_bytes":   argsBytes,
			"result_bytes": resultBytes,
			"started_at":   startedAt,
		}
		if status == "success" {
			key := [2]string{td.branch, toolName}
			if list := evQueue[key]; len(list) > 0 {
				if list[0].req != "" {
					entry["request_preview"] = list[0].req
				}
				if len(list[0].gaps) > 0 {
					entry["gaps"] = list[0].gaps
				}
				evQueue[key] = list[1:]
			}
		}
		td.tools = append(td.tools, entry)
	}
	if err := tRows.Err(); err != nil {
		tRows.Close()
		return nil, err
	}
	tRows.Close()

	branchOrder := make([]string, 0)
	byBranch := map[string][]map[string]any{}
	for _, td := range turns {
		if _, exists := byBranch[td.branch]; !exists {
			branchOrder = append(branchOrder, td.branch)
		}
		stepNo := len(byBranch[td.branch]) + 1
		byBranch[td.branch] = append(byBranch[td.branch], map[string]any{
			"turn":          stepNo,
			"run_key":       td.runKey,
			"status":        td.status,
			"input_tokens":  td.inTok,
			"output_tokens": td.outTok,
			"total_ms":      td.totalMS,
			"tools":         td.tools,
		})
	}
	out := make([]map[string]any, 0, len(branchOrder))
	for _, b := range branchOrder {
		out = append(out, map[string]any{
			"branch_id": b,
			"turns":     byBranch[b],
		})
	}
	return out, nil
}

func summarizeFactPackForRead(value any) any {
	items, ok := value.([]any)
	if !ok {
		return value
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		object, ok := item.(map[string]any)
		if !ok || object["kind"] != "market_facts_pack" {
			out = append(out, item)
			continue
		}
		out = append(out, map[string]any{
			"kind": "market_facts_pack", "schema": object["schema"],
			"captured_at": object["captured_at"], "cutoff_at": object["cutoff_at"],
			"digest": object["digest"], "coverage": object["coverage"], "frozen": true,
			"note": "事实包已落库，内容按运行回查，不在列表里展开",
		})
	}
	return out
}

func snapshotBoolean(value any, key string) bool {
	object, ok := value.(map[string]any)
	if !ok {
		return false
	}
	boolean, _ := object[key].(bool)
	return boolean
}

func nullIntValue(value sql.NullInt64) any {
	if value.Valid {
		return value.Int64
	}
	return nil
}

func numberValue(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

type cronSchedule struct {
	minute, hour, dayOfMonth, month, dayOfWeek cronField
}

type cronField struct {
	any    bool
	values map[int]bool
}

func parseCron(expr string) (cronSchedule, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return cronSchedule{}, errors.New("必须是 5 段 cron")
	}
	minute, err := parseCronField(fields[0], 0, 59)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("分钟段：%w", err)
	}
	hour, err := parseCronField(fields[1], 0, 23)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("小时段：%w", err)
	}
	dayOfMonth, err := parseCronField(fields[2], 1, 31)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("日期段：%w", err)
	}
	month, err := parseCronField(fields[3], 1, 12)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("月份段：%w", err)
	}
	dayOfWeek, err := parseCronField(fields[4], 0, 7)
	if err != nil {
		return cronSchedule{}, fmt.Errorf("星期段：%w", err)
	}
	if dayOfWeek.values[7] {
		dayOfWeek.values[0] = true
	}
	return cronSchedule{minute: minute, hour: hour, dayOfMonth: dayOfMonth, month: month, dayOfWeek: dayOfWeek}, nil
}

func parseCronField(expr string, min, max int) (cronField, error) {
	field := cronField{any: strings.TrimSpace(expr) == "*", values: map[int]bool{}}
	for _, part := range strings.Split(expr, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return field, errors.New("存在空分段")
		}
		step := 1
		base := part
		if index := strings.Index(part, "/"); index >= 0 {
			base = part[:index]
			parsed, err := strconv.Atoi(part[index+1:])
			if err != nil || parsed <= 0 {
				return field, errors.New("步长非法")
			}
			step = parsed
		}
		start, end := min, max
		switch {
		case base == "*":
		case strings.Contains(base, "-"):
			pieces := strings.SplitN(base, "-", 2)
			left, err := strconv.Atoi(pieces[0])
			if err != nil {
				return field, errors.New("范围起点非法")
			}
			right, err := strconv.Atoi(pieces[1])
			if err != nil {
				return field, errors.New("范围终点非法")
			}
			start, end = left, right
		default:
			value, err := strconv.Atoi(base)
			if err != nil {
				return field, errors.New("数值非法")
			}
			start, end = value, value
		}
		if start < min || end > max || end < start {
			return field, fmt.Errorf("超出范围 %d-%d", min, max)
		}
		for value := start; value <= end; value += step {
			field.values[value] = true
		}
	}
	return field, nil
}

func (schedule cronSchedule) matches(value time.Time) bool {
	if !schedule.minute.values[value.Minute()] || !schedule.hour.values[value.Hour()] || !schedule.month.values[int(value.Month())] {
		return false
	}
	domMatch := schedule.dayOfMonth.any || schedule.dayOfMonth.values[value.Day()]
	dowMatch := schedule.dayOfWeek.any || schedule.dayOfWeek.values[int(value.Weekday())]
	if schedule.dayOfMonth.any || schedule.dayOfWeek.any {
		return domMatch && dowMatch
	}
	return domMatch || dowMatch
}

// Only show confirmed open dates; missing calendar rows cannot trigger checks.
func (a *API) nextEntryChecks(ctx context.Context, from time.Time) ([]time.Time, error) {
	loc := shanghaiLocation()
	rows, err := a.store.OLTP.Reader.QueryContext(ctx, `SELECT trade_date FROM market_trading_day WHERE trade_date>=? AND is_open=1 ORDER BY trade_date LIMIT 3`, from.In(loc).Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var times []time.Time
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			return nil, err
		}
		for _, clock := range []string{"10:30", "14:00"} {
			at, err := time.ParseInLocation("2006-01-02 15:04", day+" "+clock, loc)
			if err != nil {
				return nil, err
			}
			if at.After(from) && len(times) < 3 {
				times = append(times, at)
			}
		}
	}
	return times, rows.Err()
}

func nextCronTimes(expr string, count int, from time.Time) ([]time.Time, error) {
	schedule, err := parseCron(expr)
	if err != nil {
		return nil, err
	}
	location := shanghaiLocation()
	current := from.In(location).Truncate(time.Minute).Add(time.Minute)
	out := make([]time.Time, 0, count)
	for i := 0; i < 366*24*60 && len(out) < count; i++ {
		if schedule.matches(current) {
			out = append(out, current)
			if len(out) >= count {
				break
			}
			current = current.Add(time.Minute)
			continue
		}
		current = current.Add(time.Minute)
	}
	return out, nil
}

func shanghaiLocation() *time.Location {
	if location, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return location
	}
	return time.FixedZone("CST", 8*60*60)
}

func describeCron(expr string, tradingDayOnly bool, jobType string) string {
	if expr == scheduler.EntryCheckCron {
		return "每交易日 10:30、14:00（北京时间）"
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return "按计划 " + expr
	}
	minute, errMinute := strconv.Atoi(fields[0])
	hours := strings.Split(fields[1], ",")
	times := make([]string, 0, len(hours))
	for _, hourText := range hours {
		hour, err := strconv.Atoi(hourText)
		if errMinute != nil || err != nil {
			return "按计划 " + expr
		}
		times = append(times, fmt.Sprintf("%02d:%02d", hour, minute))
	}
	prefix := "每天"
	if tradingDayOnly || fields[4] == "1-5" {
		prefix = "每交易日"
	}
	if jobType == "datasource" && fields[4] == "6" {
		prefix = "每周六"
	}
	return prefix + " " + strings.Join(times, "、") + "（北京时间）"
}

func assertCronDeadline(expr, deadline, taskName string) error {
	times, err := nextCronTimes(expr, 30, time.Now())
	if err != nil {
		return badRequest("cron 非法：" + err.Error())
	}
	late := make([]string, 0)
	for _, item := range times {
		clock := item.In(shanghaiLocation()).Format("15:04")
		if clock >= deadline {
			late = append(late, clock)
		}
	}
	if len(late) > 0 {
		unique := make([]string, 0)
		seen := map[string]struct{}{}
		for _, item := range late {
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
			unique = append(unique, item)
		}
		return badRequest(fmt.Sprintf("执行时点越过「%s」的硬截止 %s：%s 触发只会被记成错过窗口；请改到 %s 之前",
			taskName, deadline, strings.Join(unique, "、"), deadline))
	}
	return nil
}
