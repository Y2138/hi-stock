package research

import (
	"slices"
	"time"
)

// Catalog describes logical projections, not physical tables, live data or grants.
// A version identifies both the field contract and the comparison rules.
const CatalogVersion = "research.catalog.v1"

type DataCatalog struct {
	Version       string       `json:"version"`
	Timezone      string       `json:"timezone"`
	TimePolicy    string       `json:"time_policy"`
	MissingPolicy string       `json:"missing_policy"`
	Datasets      []Dataset    `json:"datasets"`
	Comparability []Comparison `json:"comparability"`
}

type Dataset struct {
	ID           string   `json:"id"`
	Grain        string   `json:"grain"`
	Key          []string `json:"key"`
	Fields       []string `json:"fields"` // Includes the key; never expose the full raw payload.
	Join         string   `json:"join"`
	Unit         string   `json:"unit"`
	EventTime    string   `json:"event_time"`
	Availability string   `json:"availability"`
	Replay       string   `json:"replay"`
	Cost         string   `json:"cost"`
	Example      string   `json:"example"`
}

type Comparison struct {
	Dataset   string `json:"dataset"`
	Condition string `json:"condition"`
	Allowed   string `json:"allowed"`
	Otherwise string `json:"otherwise"`
}

func Catalog() DataCatalog {
	c := DataCatalog{
		Version: CatalogVersion, Timezone: "Asia/Shanghai",
		TimePolicy:    "按每个决策时点核验 event_time≤as_of 且 available_at≤knowledge_cutoff；只用当时可见的最新版本。A股按开市日，历史缺版本只作事后研究，不能以今天的补采冒充当时已知。",
		MissingPolicy: "空值、缺段、停牌均不补零；无覆盖统计不表示零覆盖。查询时另报数据版本、起止、缺口、可用时间和实际成本。",
	}
	add := func(id, grain string, key, fields []string, join, unit, event, available, replay, cost, example string) {
		c.Datasets = append(c.Datasets, Dataset{id, grain, key, slices.Concat(key, fields), join, unit, event, available, replay, cost, example})
	}
	const stock = "code→标的 N:1，按当时身份"
	const bars = "code、bar_date 与同一交易时段 1:1；先选一致的复权链和来源"
	const fetched = "fetched_at（本地采集时间）"
	const cutoff = "仅可回放截止前留存版本"
	add("instruments", "标的身份", []string{"code"}, []string{"name", "kind", "exchange", "currency", "lifecycle_status"}, "证券含交易所，不按简称关联", "币种见 currency", "身份有效期", "created_at、updated_at", "现行目录不能还原历史上市范围；无旧版本只作当前截面", "低", "区分同名指数与股票")
	add("trading_days", "市场自然日", []string{"trade_date"}, []string{"is_open"}, "trade_date→交易日 1:1", "布尔", "trade_date", fetched, "缺日历不跨日推算，不将未来开市计划视为已成交", "低", "取前一开市日")
	add("industry_members", "行业成员有效区间", []string{"board_code", "code", "effective_from"}, []string{"effective_to"}, "行业与证券 N:M；按交易日区间连接", "日期", "[effective_from,effective_to)", "created_at，变更须核采集批次", "无历史成分不回填；未到期的未来退出日不可见", "中", "重建当日行业母集，保留后续退出者")
	add("concept_members", "概念成员快照", []string{"snapshot_id", "code"}, []string{"concept_id", "weight", "effective_date", "observed_at"}, "概念与证券 N:M，选定版本后按证券去重", "权重按来源", "effective_date、observed_at", "快照 available_at 与成员 created_at 的较晚值", "只选当时已知的有效快照；重叠概念不得加总", "中", "比较两版概念成分变化")
	ohlcv := []string{"open", "high", "low", "close", "prev_close", "volume", "volume_unit", "turnover"}
	const units = "股票价元、指数点；量见 volume_unit，成交额元"
	add("daily_bars", "标的日线", []string{"code", "bar_date", "adjustment", "channel"}, ohlcv, bars, units, "A股 bar_date 15:00，非日期标签零点", fetched, "收盘前抓取非收盘事实；跨除权先核同基准和前收", "中", "同复权口径的多日量价")
	add("intraday_30m", "完整半小时段", []string{"code", "bar_date", "bar_time", "adjustment", "channel"}, ohlcv, bars, units, "bar_time 为段末，午休不计", fetched, "按共同完整段比较；不足8段不当全天", "高", "分别比较市场下杀和反抽窗口的相对收益")
	add("quotes", "实时报价", []string{"code", "as_of"}, []string{"price", "change_pct"}, stock, "元或点、%", "逐标的报价时刻", "快照获取时间", "仅当前或已冻结快照；无历史快照不可回测", "高", "在计划有效时段核价")
	add("corporate_actions", "公司行动", []string{"code", "ex_date"}, []string{"dividend_per_share", "bonus_per_share", "rights_ratio", "rights_price"}, stock, "元/股、每股比例", "ex_date", fetched, "禁止用未来除权因子修订历史判断", "低", "检查前收与复权链断点")
	add("limit_events", "涨跌停及炸板事件", []string{"code", "trade_date", "event_type"}, []string{"event_price", "streak_count", "open_count", "first_event_time", "last_event_time", "seal_money"}, stock, "元、板、次", "已知事件时间；最终状态按收盘", fetched, "开板次数缺失不等于零；不能由涨幅推断连板", "中", "核对首板和晋级")
	add("funds", "日度资金序列", []string{"trade_date", "metric", "series"}, []string{"value", "unit"}, "同指标同序列按交易日 1:1", "逐行 unit", "trade_date", fetched, "成交额≠净流入，份额≠金额，未发布不补零", "低", "比较融资余额变化")
	add("futures", "合约日度事实", []string{"code", "trade_date"}, []string{"settlement", "prev_settlement", "open_interest"}, "同日主连按 method_code 映射真实合约 N:1", "按合约报价单位、手", "合约所属交易日，含夜盘", fetched, "换月须核映射与调整；结算价非公司售价", "中", "辨别换月跳变")
	add("factors", "产业因子修订", []string{"series_code", "period_end", "revision_no"}, []string{"period_start", "value", "unit", "published_at"}, "序列与观测 1:N，同周期取可用修订", "序列 unit", "published_at 按来源时区", fetched, cutoff, "中", "检查价格到利润的传导滞后")
	add("financials", "已核财报版本", []string{"code", "report_period", "as_of_date", "ref"}, []string{"revenue", "net_profit", "parent_net_profit", "operating_cashflow", "roe"}, stock, "人民币元、ROE %；累计非单季", "核实的披露日 as_of_date，不是 report_period", "created_at（本地可用）", "日期精度不作当日盘中归因，未核披露日不入算", "中", "同报告期归母同比")
	add("valuations", "估值快照", []string{"code", "as_of_date", "ref"}, []string{"pe_ttm", "pb", "ps_ttm", "market_cap"}, stock, "倍、人民币元", "as_of_date", "created_at", "点时版本缺失不可用最新估值回填", "低", "同业估值对照")
	add("disclosures", "公司公告", []string{"code", "ref"}, []string{"disclosure_day", "title", "kind", "report_period", "page_count"}, "公告与正文 1:0..1", "日期、页", "disclosure_day", "目录与正文分别核 fetched_at", "仅有标题不推断正文；无精确发布时刻不归因盘中波动", "中", "按页核实财报更正")
	add("news", "新闻事件", []string{"ref"}, []string{"title", "source_name", "published_at", "source_level"}, "消息与标的 N:M，按 ref 去重", "事件", "published_at", fetched, "晚于报价只作后续线索，不能等同公告", "中", "比对催化与行情先后")
	add("forecasts", "已发布判断", []string{"run_id", "code"}, []string{"analysis_at", "for_date", "published_at", "formal", "point_pct", "low_pct", "high_pct"}, "运行与预测 1:N，区分适用日", "相对前收 %", "analysis_at", "published_at 及实际完成时间", "旧预测不是事实，不混入事后标签", "低", "对照同日不同版本")
	add("evidence", "脱敏工具证据", []string{"ref"}, []string{"as_of", "available_at", "data_version", "data_kind"}, "授权运行与证据 1:N", "按来源", "as_of", "available_at", "只读本授权投影；无原始切片不可重算", "低", "核查原结论数据版本")
	add("experience", "可用经验版本", []string{"ref", "memory_version"}, []string{"summary", "invalidation", "last_verified_at"}, "版本与案例 N:M，按权限过滤", "案例", "版本生效时间", "版本创建或更新时刻", "未保留原版不做历史盲测，经验不是市场事实", "低", "查历史反例和适用边界")
	c.Comparability = []Comparison{
		{"instruments", "身份及上市状态有当时的版本", "重建当时标的范围", "仅展示现行目录，披露幸存者偏差"},
		{"trading_days", "开市状态完整且可知", "按交易日对齐", "缺口处断开，不按自然日递推"},
		{"daily_bars", "同一复权基准、单位及前收链，日线已收盘", "比较跨日价格与量能", "分组或剔除；不可跨除权拼接"},
		{"intraday_30m", "双方完整段且起止对齐", "比较共同窗口并报告覆盖", "缺段不补，未发生反弹不计零收益"},
		{"industry_members", "当日有效且成员变更当时已知", "按当日母集计算", "只看可核截面，不用今天成员回测"},
		{"concept_members", "快照生效且当时已可用", "同一修订内去重", "无对应版本不能跨时点推断"},
		{"financials", "同报告期、同口径，披露时间和本地可用时间均合格", "可比组同比", "晚到或未核数据仅作事后研究"},
		{"quotes", "有原时点冻结报价且时段有效", "核实当时价格位置", "历史缺失不以昨收代答"},
		{"forecasts", "发布早于观察，标签后置隔离", "仅用发布后完整区间核验", "未来结果不进入预测；触价不证明成交"},
		{"corporate_actions", "行动已知且已生效", "校验前收链", "缺因子不得跨除权日推断收益"},
		{"limit_events", "同市场范围、事件定义和统计截止", "比较连板及开板记录", "缺记录不能判定未发生"},
		{"funds", "同 metric、series、unit 和可用日期", "比较可比余额或份额", "不跨单位拼接"},
		{"futures", "同合约口径或有可核换月映射", "核验合约变动", "禁止把换月价差当涨跌"},
		{"factors", "同频率、单位且版本可见", "计算可比窗口变化", "修订后数据不回填当时判断"},
		{"valuations", "同一估值口径、时点及行业", "比较有意义的倍数", "亏损公司不按负市盈率判便宜"},
		{"disclosures", "公告和正文已分别可见", "逐页引用", "未取得正文不推断经营数值"},
		{"news", "消息发布时间早于行情变化且来源可核", "作为待检验线索", "禁止事后归因"},
		{"evidence", "授权、版本、输入可核", "重放当时证据", "仅回读有权限的摘要，不承诺可重算"},
		{"experience", "在授权范围内且当时已经生效", "作为可反驳的参考", "禁用事后经验及其派生结果"},
	}
	return c
}

// CatalogFor projects the host's allowlist. No permissions means no discovery.
func CatalogFor(ids ...string) DataCatalog {
	c := Catalog()
	c.Datasets = slices.DeleteFunc(c.Datasets, func(d Dataset) bool { return !slices.Contains(ids, d.ID) })
	c.Comparability = slices.DeleteFunc(c.Comparability, func(r Comparison) bool { return !slices.Contains(ids, r.Dataset) })
	return c
}

// VisibleAt checks the two independent clocks. When only a disclosure date
// is known, do not assign it a precise same-day publication time.
func VisibleAt(event, available, asOf, cutoff time.Time, dateOnly bool) bool {
	if event.IsZero() || available.IsZero() || asOf.IsZero() || cutoff.IsZero() || event.After(asOf) || available.After(cutoff) || event.After(available) || asOf.After(cutoff) {
		return false
	}
	if !dateOnly {
		return true
	}
	return event.In(catalogZone).Format(time.DateOnly) < asOf.In(catalogZone).Format(time.DateOnly)
}

var catalogZone = time.FixedZone("Asia/Shanghai", 8*3600)

// MembershipAt uses verified ISO trading dates; effective_to is exclusive.
func MembershipAt(day, from, to string, created, cutoff time.Time) bool {
	for _, d := range []string{day, from, to} {
		if _, err := time.Parse(time.DateOnly, d); err != nil && d != "" {
			return false
		}
	}
	return day != "" && from != "" && from <= day && (to == "" || day < to) && !created.IsZero() && !created.After(cutoff) && day <= cutoff.In(catalogZone).Format(time.DateOnly)
}
