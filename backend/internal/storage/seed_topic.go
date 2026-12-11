package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// 主题研究首批主题与标的种子。
//
// 口径来源：
//   - 主题/分支/任务划分与锚定关系：specs/主题研究/评审说明.md 第 1 节；
//   - 标的唯一主行业：docs/product/策略口径与提示词规范.md 第七章 THS881-v1，
//     同一股票在不同主题使用同一主行业，不按主题目录重选。
//
// 种子使用 INSERT OR IGNORE，空库与已有库均可重复执行。

// topicSeed 是一条主题（分支）种子。
type topicSeed struct {
	Code           string
	JobCode        string
	BranchID       string
	Category       string
	Name           string
	IndustryIndex  string
	CommodityCodes []string
	FocusPrompt    string
	SortOrder      int
}

// topicSymbolSeed 是一条主题标的种子。
type topicSymbolSeed struct {
	TopicCode  string
	SymbolCode string
	SymbolName string
	Industry   string
	AnchorType string
	AnchorNote string
	Tradable   bool
	SortOrder  int
}

const (
	anchorDirect  = "direct"
	anchorSemi    = "semi"
	anchorProxy   = "proxy"
	anchorWeak    = "ref"
	categoryCommo = "commodity"
	categoryInd   = "industry"
)

func topicSeeds() []topicSeed {
	return []topicSeed{
		{
			Code:           "copper",
			JobCode:        "topic_nonferrous",
			BranchID:       "copper",
			Category:       categoryCommo,
			Name:           "铜",
			IndustryIndex:  "881168.TI",
			CommodityCodes: []string{"CU0"},
			SortOrder:      10,
			FocusPrompt: "铜看冶炼与矿端两条利润线索：矿端关注铜精矿现货加工费（TC）与矿山扰动、库存与进口节奏，冶炼端关注加工费压缩后的毛利与库存收益。" +
				"把沪铜主连趋势与 LME 库存、美元指数一起读，判断价格变化对冶炼加工费和库存收益的方向。" +
				"紫金矿业按主行业 881169 贵金属评分，铜价只作经营暴露证据，不能当直锚；江西铜业、云南铜业无商品锚，走基本面与主营证据。" +
				"结论必须落到 A 股标的：给出当前价位置、均线位置、强压力位与扣费盈亏比，再给 1–100 进场推荐度与四档结论。" +
				"商品序列最新期与交易日相差超过 3 个交易日时按缺失写，不得当当日边际。",
		},
		{
			Code:           "lithium",
			JobCode:        "topic_nonferrous",
			BranchID:       "lithium",
			Category:       categoryCommo,
			Name:           "锂",
			IndustryIndex:  "881267.TI",
			CommodityCodes: []string{"LC0"},
			SortOrder:      20,
			FocusPrompt: "锂看供给节奏与价格对不对：碳酸锂主连趋势、锂盐冶炼利润、库存与盐湖/锂辉石成本曲线是核心证据。" +
				"盐湖股份、藏格矿业主行业为 881263 农化制品，钾肥与盐湖提锂并存，商品证据只作经营暴露，评分行业不改；中矿资源按 881170 小金属。" +
				"锂仓单等已知死序列先核最新期，超容差按缺失写并在正文标背景数据。" +
				"五只标的都要给当前价位置、强压力位、多档支撑与扣费盈亏比，价格处在成本曲线高位时说明挤压下行的幅度。" +
				"结论给出 1–100 进场推荐度与四档结论，数据缺口逐项写明，不编造数值。",
		},
		{
			Code:           "gold",
			JobCode:        "topic_nonferrous",
			BranchID:       "gold",
			Category:       categoryCommo,
			Name:           "金",
			IndustryIndex:  "881169.TI",
			CommodityCodes: []string{"AU0"},
			SortOrder:      30,
			FocusPrompt: "金看实际利率与避险强弱：沪金主连趋势、美元指数、美债实际利率与央行购金节奏是主要证据，" +
				"金价上涨对采选冶炼毛利是直接正向传导，产量与克金成本决定弹性。" +
				"山东黄金、中金黄金为直锚；紫金矿业在本主题为弱锚，公司铜占比更高，标称「弱锚」并按 B 类写基本面。" +
				"要区分金价的趋势阶段与 A 股标的的跟涨滞后，避免只凭商品新高就给高分。" +
				"给出当前价位置、均线位置、强压力位与扣费盈亏比，再给 1–100 进场推荐度与四档结论。",
		},
		{
			Code:           "aluminum",
			JobCode:        "topic_nonferrous",
			BranchID:       "aluminum",
			Category:       categoryCommo,
			Name:           "铝",
			IndustryIndex:  "881168.TI",
			CommodityCodes: []string{"AL0"},
			SortOrder:      40,
			FocusPrompt: "铝看电解铝利润与电价成本：沪铝主连趋势、氧化铝价格、电解铝社会库存与云南水电/自备电成本是核心。" +
				"成本端氧化铝与电力价格上行会压缩冶炼毛利，价格上行则放大利润弹性，方向要写清。" +
				"中国铝业、云铝股份、神火股份为直锚，注意云铝水电投产节奏与神火云南产量转移的产能变化。" +
				"铝锌库存为已知串号风险案例，两条序列数值相同或相邻期毫厘不差时先核串号，可疑写「待核」不当证据。" +
				"给出当前价位置、均线位置、强压力位与扣费盈亏比，再给 1–100 进场推荐度与四档结论。",
		},
		{
			Code:           "steel",
			JobCode:        "topic_steel",
			BranchID:       "main",
			Category:       categoryInd,
			Name:           "钢铁",
			IndustryIndex:  "881112.TI",
			CommodityCodes: []string{},
			SortOrder:      50,
			FocusPrompt: "钢铁走行业供需与吨钢利润：粗钢产量、高炉开工率、五大钢材品种库存与螺纹/热卷价差判断供需强弱，" +
				"铁矿石与焦炭成本决定吨钢毛利方向，长板材结构差异影响单家公司弹性。" +
				"宝钢股份、华菱钢铁、南钢股份均为半锚（产品端有锚、成本端缺数），价差算不出来要写明成本端缺什么。" +
				"行业指数 881112 用于相对强弱与结构确认，不能替代个股盈亏比。" +
				"给出三家标的当前价位置、强压力位与扣费盈亏比，再给 1–100 进场推荐度与四档结论。",
		},
		{
			Code:           "pv",
			JobCode:        "topic_pv",
			BranchID:       "main",
			Category:       categoryInd,
			Name:           "光伏设备",
			IndustryIndex:  "881279.TI",
			CommodityCodes: []string{},
			SortOrder:      60,
			FocusPrompt: "光伏设备看资本开支与订单：电池片/组件扩产节奏、TOPCon 与 HJT 技术路线渗透率、设备招标与验收周期决定订单， " +
				"组件价格与行业价格竞争决定下游扩产意愿，从而传导到设备端营收确认。" +
				"迈为股份为不可交易标的，只做观察与行业景气读数，必须显式标注「不可交易、仅观察」，不进可入场推荐。" +
				"行业指数 881279 用于结构与相对强弱，创业板权限门禁不因行业映射解除。" +
				"给出技术面读数、强压力位与观察条件，结论只能落在观察档。",
		},
		{
			Code:           "livestock",
			JobCode:        "topic_livestock",
			BranchID:       "main",
			Category:       categoryInd,
			Name:           "养殖",
			IndustryIndex:  "881102.TI",
			CommodityCodes: []string{},
			SortOrder:      70,
			FocusPrompt: "养殖看猪周期位置：能繁母猪存栏与去化速度、生猪均价与自繁自养利润、出栏量与成本（料肉比）领先股价，" +
				"猪价上行放大利润弹性，下行则考验成本控制与资产负债率。" +
				"牧原股份自繁自养模式成本领先，神农集团生猪养殖与饲料屠宰配套，二者成本结构不同要分别写。" +
				"判断当前处在周期底部、上行或见顶阶段，再决定给高分的条件是价格位置还是业绩弹性。" +
				"给出当前价位置、均线位置、强压力位与扣费盈亏比，再给 1–100 进场推荐度与四档结论。",
		},
		{
			Code:           "electronics",
			JobCode:        "topic_electronics",
			BranchID:       "main",
			Category:       categoryInd,
			Name:           "消费电子",
			IndustryIndex:  "881124.TI",
			CommodityCodes: []string{},
			SortOrder:      80,
			FocusPrompt: "消费电子看终端出货与客户结构：手机/PC 出货量、AI 硬件新品周期、大客户订单份额与毛利率是主线，" +
				"立讯精密以连接器与整机组装切入，客户集中度与大客户新机排产是最大变量。" +
				"AI 服务器与可穿戴是新增量，但要区分预期与已确认订单；消息面只在 48 小时内且有来源链接时作当日证据。" +
				"行业指数 881124 用于相对强弱与结构确认。" +
				"给出当前价位置、均线位置、强压力位与扣费盈亏比，再给 1–100 进场推荐度与四档结论。",
		},
	}
}

func topicSymbolSeeds() []topicSymbolSeed {
	return []topicSymbolSeed{
		// 铜
		{"copper", "601899.SH", "紫金矿业", "881169.TI", anchorDirect, "铜金多金属矿业；按供应商归属贵金属，铜价作经营暴露证据", true, 10},
		{"copper", "600362.SH", "江西铜业", "881168.TI", anchorNone, "铜采选冶炼加工，无单品种直接锚定", true, 20},
		{"copper", "000878.SZ", "云南铜业", "881168.TI", anchorNone, "铜冶炼产业链，无单品种直接锚定", true, 30},
		// 锂
		{"lithium", "002460.SZ", "赣锋锂业", "881267.TI", anchorDirect, "锂资源及锂化合物收入直接对应碳酸锂", true, 10},
		{"lithium", "002466.SZ", "天齐锂业", "881267.TI", anchorDirect, "锂矿及锂化合物收入直接对应碳酸锂", true, 20},
		{"lithium", "000792.SZ", "盐湖股份", "881263.TI", anchorDirect, "钾肥与盐湖提锂并存，主行业归农化制品", true, 30},
		{"lithium", "002738.SZ", "中矿资源", "881170.TI", anchorDirect, "锂、铯铷资源与加工，主行业归小金属", true, 40},
		{"lithium", "000408.SZ", "藏格矿业", "881263.TI", anchorDirect, "钾肥、盐湖锂业务，主行业归农化制品", true, 50},
		// 金
		{"gold", "600547.SH", "山东黄金", "881169.TI", anchorDirect, "黄金采选冶炼，金价直接对应毛利", true, 10},
		{"gold", "600489.SH", "中金黄金", "881169.TI", anchorDirect, "黄金采选冶炼，金价直接对应毛利", true, 20},
		{"gold", "601899.SH", "紫金矿业", "881169.TI", anchorWeak, "弱锚：铜占比更高，金价只作经营暴露背景", true, 30},
		// 铝
		{"aluminum", "601600.SH", "中国铝业", "881168.TI", anchorDirect, "氧化铝与电解铝一体化，铝价直接对应主营", true, 10},
		{"aluminum", "000807.SZ", "云铝股份", "881168.TI", anchorDirect, "水电铝一体化，铝价直接对应主营", true, 20},
		{"aluminum", "000933.SZ", "神火股份", "881168.TI", anchorDirect, "电解铝与煤炭双主业，铝价直接对应主营", true, 30},
		// 钢铁
		{"steel", "600019.SH", "宝钢股份", "881112.TI", anchorSemi, "半锚：板材产品端有锚，成本端缺数", true, 10},
		{"steel", "000932.SZ", "华菱钢铁", "881112.TI", anchorSemi, "半锚：钢材产品端有锚，成本端缺数", true, 20},
		{"steel", "600282.SH", "南钢股份", "881112.TI", anchorSemi, "半锚：中厚板产品端有锚，成本端缺数", true, 30},
		// 光伏设备
		{"pv", "300751.SZ", "迈为股份", "881279.TI", anchorNone, "不可交易，仅观察；创业板权限门禁不因行业映射解除", false, 10},
		// 养殖
		{"livestock", "002714.SZ", "牧原股份", "881102.TI", anchorNone, "生猪养殖，自繁自养成本领先", true, 10},
		{"livestock", "605296.SH", "神农集团", "881102.TI", anchorNone, "生猪养殖及配套饲料屠宰", true, 20},
		// 消费电子
		{"electronics", "002475.SZ", "立讯精密", "881124.TI", anchorNone, "连接器与整机组装，大客户份额为最大变量", true, 10},
	}
}

const anchorNone = "none"

// SeedResearchTopics 幂等写入主题研究与标的种子。
//
// 只新增缺失记录，不覆盖已有配置，便于已有库平滑升级且保留手工调整。
func SeedResearchTopics(ctx context.Context, store *SQLiteStore) error {
	if store == nil || store.Writer == nil {
		return fmt.Errorf("seed research topics: sqlite store is not open")
	}

	return store.WithTx(ctx, func(tx *sql.Tx) error {
		return seedResearchTopicsTx(ctx, tx)
	})
}

func seedResearchTopicsTx(ctx context.Context, tx *sql.Tx) error {
	for _, topic := range topicSeeds() {
		codes, err := json.Marshal(topic.CommodityCodes)
		if err != nil {
			return fmt.Errorf("marshal commodity codes for topic %s: %w", topic.Code, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO research_topic
				(code, job_code, branch_id, category, name, industry_index_code,
				 commodity_codes_json, focus_prompt, enabled, sort_order)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?)
		`, topic.Code, topic.JobCode, topic.BranchID, topic.Category, topic.Name,
			topic.IndustryIndex, string(codes), topic.FocusPrompt, topic.SortOrder); err != nil {
			return fmt.Errorf("seed research topic %s: %w", topic.Code, err)
		}
	}

	for _, symbol := range topicSymbolSeeds() {
		tradable := 0
		if symbol.Tradable {
			tradable = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO research_topic_symbol
				(topic_code, symbol_code, symbol_name, industry_code, anchor_type,
				 anchor_note, tradable, sort_order)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, symbol.TopicCode, symbol.SymbolCode, symbol.SymbolName, symbol.Industry,
			symbol.AnchorType, symbol.AnchorNote, tradable, symbol.SortOrder); err != nil {
			return fmt.Errorf("seed research symbol %s/%s: %w", symbol.TopicCode, symbol.SymbolCode, err)
		}
	}
	return nil
}
