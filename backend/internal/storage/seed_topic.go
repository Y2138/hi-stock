package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// 周期研究主题与标的种子及平滑迁移。
//
// 口径来源：specs/周期研究升级/评审说明.md 第 3、7 节。
//   - 4 大分组的强周期主题统一挂载到 workbench_cyclical_weekly，全主板可交易标的；
//   - 清理非周期主题 electronics（消费电子），将 pv（光伏）原不可交易标的替换为可交易主板龙头；
//   - 区分 futures（期货驱动）与 capacity（产能/资源驱动）两种硬算模式；
//   - 幂等兼容空库与已有 oltp.db 平滑升级，不覆盖手工调整过的配置。

type topicSeed struct {
	Code           string
	JobCode        string
	BranchID       string
	Category       string
	Name           string
	IndustryIndex  string
	CommodityCodes []string
	DriverMode     string
	SpreadFormula  string
	FocusPrompt    string
	SortOrder      int
}

type topicSymbolSeed struct {
	TopicCode  string
	SymbolCode string
	SymbolName string
	Industry   string
	AnchorType string
	AnchorNote string
	ChainRole  string
	Tradable   bool
	SortOrder  int
}

const (
	anchorDirect = "direct"
	anchorSemi   = "semi"
	anchorProxy  = "proxy"
	anchorWeak   = "ref"
	anchorNone   = "none"

	categoryMetals    = "metals"
	categoryEnergy    = "energy"
	categoryAgri      = "agri"
	categoryCapacity  = "capacity"
	driverFutures     = "futures"
	driverCapacity    = "capacity"
	cyclicalJobCode   = "workbench_cyclical_weekly"
	roleUpstream      = "upstream_resource"
	roleIntegrated    = "integrated_leader"
	roleMidstream     = "midstream_smelting"
	roleCostLeader    = "cost_leader"
	roleWindTurbine   = "wind_turbine"
	roleWindComponent = "wind_component"
)

func topicSeeds() []topicSeed {
	return []topicSeed{
		{
			Code:           "copper",
			JobCode:        cyclicalJobCode,
			BranchID:       "copper",
			Category:       categoryMetals,
			Name:           "铜",
			IndustryIndex:  "881168.TI",
			CommodityCodes: []string{"CUZL.SHF"},
			DriverMode:     driverFutures,
			FocusPrompt: "铜看矿端与冶炼两条利润线索：矿端关注资源自给率、矿山扰动与沪铜主连期限结构（Back/Contango），冶炼端关注铜精矿现货加工费（TC）变化对毛利的挤压或修复。" +
				"紫金矿业、洛阳钼业侧重矿端与一体化资源弹性；江西铜业、云南铜业侧重冶炼加工与库存收益，方向可能分化，必须分别拆清利润归属。" +
				"重点结合沪铜主连分位、期限结构、股商背离、财报毛利率与 PB 位置判断周期象限，不因单一技术分否决左侧机会。",
			SortOrder: 10,
		},
		{
			Code:           "aluminum",
			JobCode:        cyclicalJobCode,
			BranchID:       "aluminum",
			Category:       categoryMetals,
			Name:           "铝",
			IndustryIndex:  "881168.TI",
			CommodityCodes: []string{"ALZL.SHF"},
			DriverMode:     driverFutures,
			FocusPrompt: "铝看电解铝吨铝毛利与成本曲线：沪铝主连趋势与期限结构、氧化铝成本、电力（水电/自备电）成本与产能天花板是核心。" +
				"中国铝业氧化铝自给率高，云铝股份、神火股份侧重水电/低电价成本优势，氧化铝涨跌对一体化与外购氧化铝企业影响不同，必须写清成本传导方向。" +
				"铝锌库存若遇可疑串号写待核不当证据，缺氧化铝现货价时显式写缺项，不编造数值。",
			SortOrder: 20,
		},
		{
			Code:           "gold",
			JobCode:        cyclicalJobCode,
			BranchID:       "gold",
			Category:       categoryMetals,
			Name:           "贵金属（金）",
			IndustryIndex:  "881169.TI",
			CommodityCodes: []string{"AUZL.SHF"},
			DriverMode:     driverFutures,
			FocusPrompt: "金看实际利率、避险需求与金价向矿山盈利的兑现：沪金主连趋势、期限结构与产量/克金成本决定盈利弹性。" +
				"山东黄金、中金黄金为纯金直锚；紫金矿业为弱锚对照（铜占比更高）。" +
				"要重点检查金价与黄金股之间的股商背离（高位滞涨或回调抗跌）以及季度财报克金成本与归母利润兑现节奏，避免只凭金价新高给高分。",
			SortOrder: 30,
		},
		{
			Code:           "lithium",
			JobCode:        cyclicalJobCode,
			BranchID:       "lithium",
			Category:       categoryMetals,
			Name:           "锂",
			IndustryIndex:  "881267.TI",
			CommodityCodes: []string{"LCZL.GFE"},
			DriverMode:     driverFutures,
			FocusPrompt: "锂看产能出清节奏与成本曲线分位：碳酸锂主连趋势、期限结构、澳矿/云母/盐湖成本曲线与资本开支收缩是核心。" +
				"赣锋锂业、天齐锂业、中矿资源侧重锂矿与锂盐弹性；盐湖股份、藏格矿业具备盐湖低成本与钾肥双主业（归属农化制品）。" +
				"周期底部重点看现金流安全垫、资产负债率、PB 位置与底部股商抗跌背离，识别产能出清与拐点信号。",
			SortOrder: 40,
		},
		{
			Code:           "coal",
			JobCode:        cyclicalJobCode,
			BranchID:       "coal",
			Category:       categoryEnergy,
			Name:           "煤炭",
			IndustryIndex:  "881105.TI",
			CommodityCodes: []string{"JZL.DCE"},
			DriverMode:     driverCapacity,
			FocusPrompt: "煤炭属产能/资源驱动周期（本地仅以焦炭主连 JZL.DCE 作煤焦链旁证，无动力煤期货）。" +
				"核心看长协比例、现金流分红稳定性、港口煤价/电厂日耗线索及焦煤供需弹性。" +
				"中国神华、陕西煤业、兖矿能源侧重动力煤一体化与高现金流安全垫；山西焦煤侧重炼焦煤价格弹性。结合财报毛利率、分红率与 PB 周期位判断所处阶段。",
			SortOrder: 50,
		},
		{
			Code:           "steel",
			JobCode:        cyclicalJobCode,
			BranchID:       "steel",
			Category:       categoryEnergy,
			Name:           "黑色钢铁",
			IndustryIndex:  "881112.TI",
			CommodityCodes: []string{"RBZL.SHF", "IZL.DCE", "JZL.DCE"},
			DriverMode:     driverFutures,
			SpreadFormula:  "steel_margin",
			FocusPrompt: "钢铁核心看盘面虚拟吨钢毛利剪刀差（RB - 1.6×I - 0.5×J）的方向与分位，而非单看螺纹钢涨跌；结合螺纹、铁矿、焦炭各自期限结构判断是成本推动还是需求拉动。" +
				"宝钢股份、华菱钢铁、南钢股份均为板材龙头（半锚，盘面毛利代理不含废钢与运费差异），需核对财报毛利率、PB 破净安全垫与板材高端化结构。",
			SortOrder: 60,
		},
		{
			Code:           "chemicals",
			JobCode:        cyclicalJobCode,
			BranchID:       "chemicals",
			Category:       categoryEnergy,
			Name:           "油气与能化",
			IndustryIndex:  "881108.TI",
			CommodityCodes: []string{"SCZL.INE", "MAZL.CZC", "PPZL.DCE", "TAZL.CZC", "URZL.CZC"},
			DriverMode:     driverFutures,
			SpreadFormula:  "mto_margin",
			FocusPrompt: "油气与能化看上游油价与中下游化工加工价差的利润再分配：原油主连 SCZL.INE 决定上游油气盈利与炼化成本，盘面煤制烯烃价差（PP - 3×MA）及 PTA/尿素相对强弱反映中下游景气。" +
				"中国海油为上游纯油气弹性；宝丰能源、华鲁恒升为低成本煤化工龙头（油价高企时具备煤油替代优势）；恒力石化、荣盛石化、万华化学看大炼化/基础化工价差修复与资本开支拐点。",
			SortOrder: 70,
		},
		{
			Code:           "potash",
			JobCode:        cyclicalJobCode,
			BranchID:       "potash",
			Category:       categoryAgri,
			Name:           "钾肥",
			IndustryIndex:  "881263.TI",
			CommodityCodes: []string{"URZL.CZC"},
			DriverMode:     driverCapacity,
			FocusPrompt: "钾肥属全球寡头供给的资源周期（无国内钾肥期货，URZL.CZC 尿素仅作农化化肥景气旁证，不替代钾肥售价）。" +
				"核心看国际钾肥大合同价、港口库存、海外巨头供给扰动及国内/老挝钾矿新增产能释放节奏。" +
				"盐湖股份、藏格矿业为国内盐湖钾肥低成本压舱石（兼有盐湖提锂）；亚钾国际、东方铁塔侧重海外老挝钾矿扩产弹性。重点核对公告产能进度、财报毛利率与 PB 估值位。",
			SortOrder: 80,
		},
		{
			Code:           "livestock",
			JobCode:        cyclicalJobCode,
			BranchID:       "livestock",
			Category:       categoryAgri,
			Name:           "农牧生猪",
			IndustryIndex:  "881102.TI",
			CommodityCodes: []string{"LHZL.DCE"},
			DriverMode:     driverFutures,
			FocusPrompt: "生猪看产能去化与成本曲线：生猪主连 LHZL.DCE 趋势与期限结构（远月升水常反映产能去化预期）、月度出栏/销售均价公告、完全成本与资产负债率（熬底能力）是核心。" +
				"牧原股份自繁自养成本领先；神农集团侧重区域低成本扩张。缺能繁母猪官方存栏数据时显式标缺，优先从公告月报、期货期限结构与股商背离判断猪周期位置。",
			SortOrder: 90,
		},
		{
			Code:           "pv",
			JobCode:        cyclicalJobCode,
			BranchID:       "pv",
			Category:       categoryCapacity,
			Name:           "光伏",
			IndustryIndex:  "881279.TI",
			CommodityCodes: []string{},
			DriverMode:     driverCapacity,
			FocusPrompt: "光伏属典型重资产制造产能周期（无期货主连）。核心看硅料/组件/光伏玻璃产能出清速度、行业自律与亏损现金流边界、资本开支收缩及库存去化。" +
				"通威股份看硅料与电池一体化成本优势；隆基绿能、晶澳科技看硅片/组件出清与现金流安全垫；福莱特看光伏玻璃重资产供给格局。" +
				"底部周期重点跟踪毛利率环比拐点、经营现金流、资产负债率与 PB 分位，不以短期均线空头直接判回避。",
			SortOrder: 100,
		},
		{
			Code:           "wind",
			JobCode:        cyclicalJobCode,
			BranchID:       "wind",
			Category:       categoryCapacity,
			Name:           "风电",
			IndustryIndex:  "881280.TI",
			CommodityCodes: []string{},
			DriverMode:     driverCapacity,
			FocusPrompt: "风电按设备产能与订单周期研究。区分陆上与海上风电，跟踪招标量、中标价格、在手订单、交付与并网节奏，区分中标、收入确认和回款时点。" +
				"分风电整机和零部件判断利润传导，结合原材料成本、产能利用率、毛利率、经营现金流和 PB 分位验证景气拐点。招标、装机和订单数据缺失时明确列为缺口。",
			SortOrder: 105,
		},
		{
			Code:           "shipping",
			JobCode:        cyclicalJobCode,
			BranchID:       "shipping",
			Category:       categoryCapacity,
			Name:           "航运油运",
			IndustryIndex:  "881148.TI",
			CommodityCodes: []string{},
			DriverMode:     driverCapacity,
			FocusPrompt: "航运与油运属典型运力供给与造船周期（无本地主连期货）。核心看在手订单占比、船队老龄化、地缘航线绕行对运距的拉长、运价景气与高现金流分红。" +
				"中远海控侧重集运现金流与高分红安全垫；中远海能、招商轮船侧重油运/干散运价弹性。重点结合行业相对强弱、季报盈利兑现、公告运力变化与 PB 估值位判断周期位置。",
			SortOrder: 110,
		},
	}
}

func topicSymbolSeeds() []topicSymbolSeed {
	return []topicSymbolSeed{
		// 铜
		{"copper", "601899.SH", "紫金矿业", "881169.TI", anchorDirect, "铜金多金属矿业龙头，矿端资源自给率高，铜价作核心盈利暴露", roleUpstream, true, 10},
		{"copper", "603993.SH", "洛阳钼业", "881168.TI", anchorDirect, "海外大型铜钴矿山产能放量，矿端纯度与弹性高", roleUpstream, true, 15},
		{"copper", "600362.SH", "江西铜业", "881168.TI", anchorSemi, "铜采选冶炼一体化，冶炼占比高需兼看铜精矿加工费 TC", roleMidstream, true, 20},
		{"copper", "000878.SZ", "云南铜业", "881168.TI", anchorSemi, "铜冶炼为主、矿端自给率偏低，受加工费周期影响显著", roleMidstream, true, 30},
		// 铝
		{"aluminum", "601600.SH", "中国铝业", "881168.TI", anchorDirect, "铝土矿-氧化铝-电解铝全链一体化龙头", roleIntegrated, true, 10},
		{"aluminum", "000807.SZ", "云铝股份", "881168.TI", anchorDirect, "水电铝绿色低成本龙头，需关注云南丰枯水期电价与产能", roleCostLeader, true, 20},
		{"aluminum", "000933.SZ", "神火股份", "881168.TI", anchorDirect, "电解铝与煤炭双主业，具备低电价成本优势与高弹性", roleCostLeader, true, 30},
		// 贵金属（金）
		{"gold", "600547.SH", "山东黄金", "881169.TI", anchorDirect, "纯金采选冶炼龙头，金价直接对应利润弹性", roleUpstream, true, 10},
		{"gold", "600489.SH", "中金黄金", "881169.TI", anchorDirect, "央企黄金资源平台，金价直锚且含铜冶炼副产", roleUpstream, true, 20},
		{"gold", "601899.SH", "紫金矿业", "881169.TI", anchorWeak, "弱锚对照：铜占比更高，金价作协同资源暴露", roleIntegrated, true, 30},
		// 锂
		{"lithium", "002460.SZ", "赣锋锂业", "881267.TI", anchorDirect, "全球锂资源与锂盐一体化，周期弹性高", roleIntegrated, true, 10},
		{"lithium", "002466.SZ", "天齐锂业", "881267.TI", anchorDirect, "优质硬岩锂矿持股与锂盐加工，看锂精矿定价与出清", roleUpstream, true, 20},
		{"lithium", "002738.SZ", "中矿资源", "881170.TI", anchorDirect, "锂矿自给率提升叠加铯铷业务缓冲周期波动", roleUpstream, true, 30},
		{"lithium", "000792.SZ", "盐湖股份", "881263.TI", anchorDirect, "盐湖提锂低成本标杆，叠加钾肥双主业抗周期", roleCostLeader, true, 40},
		{"lithium", "000408.SZ", "藏格矿业", "881263.TI", anchorDirect, "盐湖锂与钾肥双轮驱动，低成本高分红特征显著", roleCostLeader, true, 50},
		// 煤炭
		{"coal", "601088.SH", "中国神华", "881105.TI", anchorNone, "煤电运一体化龙头，长协比例高、现金流与分红稳健", roleIntegrated, true, 10},
		{"coal", "601225.SH", "陕西煤业", "881105.TI", anchorNone, "优质动力煤资源低成本龙头，高股息属性突出", roleCostLeader, true, 20},
		{"coal", "600188.SH", "兖矿能源", "881105.TI", anchorNone, "海内外煤矿布局叠加煤化工，现货煤价弹性更高", roleUpstream, true, 30},
		{"coal", "000983.SZ", "山西焦煤", "881105.TI", anchorSemi, "国内炼焦煤龙头，可参考煤焦链 JZL.DCE 景气传导", roleUpstream, true, 40},
		// 黑色钢铁
		{"steel", "600019.SH", "宝钢股份", "881112.TI", anchorSemi, "高端板材一体化龙头，吨钢毛利与分红稳定性行业领先", roleIntegrated, true, 10},
		{"steel", "000932.SZ", "华菱钢铁", "881112.TI", anchorSemi, "中厚板与品种钢占比高，板材盈利弹性较好", roleCostLeader, true, 20},
		{"steel", "600282.SH", "南钢股份", "881112.TI", anchorSemi, "特钢与中厚板双轮驱动，高分红抗周期特征较强", roleCostLeader, true, 30},
		// 油气与能化
		{"chemicals", "600938.SH", "中国海油", "881107.TI", anchorDirect, "纯上游海上油气低桶油成本龙头，直接锚定原油周期", roleUpstream, true, 10},
		{"chemicals", "600989.SH", "宝丰能源", "881108.TI", anchorSemi, "现代煤化工低成本龙头，高油价下煤制烯烃价差优势突出", roleCostLeader, true, 20},
		{"chemicals", "600426.SH", "华鲁恒升", "881263.TI", anchorSemi, "煤化工多联产成本标杆，覆盖尿素与基础化工品周期", roleCostLeader, true, 30},
		{"chemicals", "600346.SH", "恒力石化", "881180.TI", anchorSemi, "大炼化-PTA-聚酯一体化龙头，看炼化与芳烃/PTA价差", roleIntegrated, true, 40},
		{"chemicals", "002493.SZ", "荣盛石化", "881180.TI", anchorSemi, "浙石化大炼化龙头，业绩高度敏感于原油与化工品裂解价差", roleMidstream, true, 50},
		{"chemicals", "600309.SH", "万华化学", "881109.TI", anchorSemi, "聚氨酯与石化一体化化工龙头，看全球供需与扩产周期", roleIntegrated, true, 60},
		// 钾肥
		{"potash", "000792.SZ", "盐湖股份", "881263.TI", anchorNone, "国内最大氯化钾盐湖资源龙头，低成本压舱石", roleCostLeader, true, 10},
		{"potash", "000408.SZ", "藏格矿业", "881263.TI", anchorNone, "国内第二大氯化钾生产商，盐湖低成本高现金流", roleCostLeader, true, 20},
		{"potash", "000893.SZ", "亚钾国际", "881263.TI", anchorNone, "海外老挝钾矿纯钾肥标的，扩产节奏与全球钾价弹性最大", roleUpstream, true, 30},
		{"potash", "002545.SZ", "东方铁塔", "881263.TI", anchorNone, "老挝钾肥产能放量叠加钢结构主业，钾肥盈利弹性显著", roleUpstream, true, 40},
		// 农牧生猪
		{"livestock", "002714.SZ", "牧原股份", "881102.TI", anchorDirect, "自繁自养完全成本行业领先，生猪周期最核心压舱石", roleCostLeader, true, 10},
		{"livestock", "605296.SH", "神农集团", "881102.TI", anchorDirect, "生猪养殖与饲料屠宰配套，成本控制优秀且出栏弹性大", roleIntegrated, true, 20},
		// 光伏
		{"pv", "600438.SH", "通威股份", "881279.TI", anchorNone, "多晶硅与电池片一体化低成本龙头，看硅料产能出清拐点", roleCostLeader, true, 10},
		{"pv", "601012.SH", "隆基绿能", "881279.TI", anchorNone, "硅片与组件龙头，看新技术路线兑现与行业现金流安全垫", roleIntegrated, true, 20},
		{"pv", "002459.SZ", "晶澳科技", "881279.TI", anchorNone, "垂直一体化组件龙头，看海外渠道盈利与行业出清进度", roleIntegrated, true, 30},
		{"pv", "601865.SH", "福莱特", "881279.TI", anchorNone, "光伏玻璃重资产龙头，窑炉冷修与产能收缩弹性直接", roleMidstream, true, 40},
		// 风电
		{"wind", "002202.SZ", "金风科技", "881280.TI", anchorNone, "风电整机，跟踪订单价格、交付规模和整机毛利率", roleWindTurbine, true, 10},
		{"wind", "601615.SH", "明阳智能", "881280.TI", anchorNone, "风电整机，跟踪海上风电项目交付和应收款回收", roleWindTurbine, true, 20},
		{"wind", "002487.SZ", "大金重工", "881280.TI", anchorNone, "风电塔筒和海上基础，跟踪海外订单交付及钢材成本传导", roleWindComponent, true, 30},
		{"wind", "603218.SH", "日月股份", "881280.TI", anchorNone, "风电铸件，跟踪产能利用率、单位成本与毛利率", roleWindComponent, true, 40},
		// 航运油运
		{"shipping", "601919.SH", "中远海控", "881148.TI", anchorNone, "全球集运龙头，在手现金充沛、高分红与运价周期并重", roleIntegrated, true, 10},
		{"shipping", "600026.SH", "中远海能", "881148.TI", anchorNone, "全球油运 VLCC 龙头，供给受限下运价弹性最大", roleUpstream, true, 20},
		{"shipping", "601872.SH", "招商轮船", "881148.TI", anchorNone, "油运+干散+LNG多元船队，周期对冲与运价弹性兼备", roleIntegrated, true, 30},
	}
}

// SeedResearchTopics 幂等升级周期研究表结构并写入强周期主题与标的。
func SeedResearchTopics(ctx context.Context, store *SQLiteStore) error {
	if store == nil || store.Writer == nil {
		return fmt.Errorf("seed research topics: sqlite store is not open")
	}

	return store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := migrateCyclicalSchemaTx(ctx, tx); err != nil {
			return err
		}
		return seedResearchTopicsTx(ctx, tx)
	})
}

func migrateCyclicalSchemaTx(ctx context.Context, tx *sql.Tx) error {
	topicCols, err := tableColumnsTx(ctx, tx, "research_topic")
	if err != nil {
		return err
	}
	for _, col := range []struct {
		name string
		ddl  string
	}{
		{"driver_mode", `ALTER TABLE research_topic ADD COLUMN driver_mode TEXT NOT NULL DEFAULT 'futures'`},
		{"spread_formula", `ALTER TABLE research_topic ADD COLUMN spread_formula TEXT NOT NULL DEFAULT ''`},
		{"config_json", `ALTER TABLE research_topic ADD COLUMN config_json TEXT NOT NULL DEFAULT '{}'`},
	} {
		if !topicCols[col.name] {
			if _, err := tx.ExecContext(ctx, col.ddl); err != nil {
				return fmt.Errorf("migrate research_topic.%s: %w", col.name, err)
			}
		}
	}

	symCols, err := tableColumnsTx(ctx, tx, "research_topic_symbol")
	if err != nil {
		return err
	}
	if !symCols["chain_role"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE research_topic_symbol ADD COLUMN chain_role TEXT NOT NULL DEFAULT 'integrated_leader'`); err != nil {
			return fmt.Errorf("migrate research_topic_symbol.chain_role: %w", err)
		}
	}
	return nil
}

func tableColumnsTx(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info("%s")`, table))
	if err != nil {
		return nil, fmt.Errorf("pragma table_info %s: %w", table, err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[strings.ToLower(name)] = true
	}
	return cols, rows.Err()
}

func seedResearchTopicsTx(ctx context.Context, tx *sql.Tx) error {
	// 1. 彻底停用非周期主题消费电子，历史数据仅保留只读。
	if _, err := tx.ExecContext(ctx, `
		UPDATE research_topic
		   SET enabled = 0, updated_at = datetime('now')
		 WHERE code = 'electronics' AND enabled <> 0
	`); err != nil {
		return fmt.Errorf("retire electronics topic: %w", err)
	}

	// 2. 移除光伏中原先不可交易的创业板迈为股份，改由可交易主板龙头承接。
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM research_topic_symbol
		 WHERE topic_code = 'pv' AND symbol_code = '300751.SZ' AND tradable = 0
	`); err != nil {
		return fmt.Errorf("retire non-tradable pv symbol: %w", err)
	}

	// 3. 幂等写入周期主题，并对仍停留在旧 topic_* 映射的已有库主题平滑升级主连与驱动模式。
	for _, topic := range topicSeeds() {
		codes, err := json.Marshal(topic.CommodityCodes)
		if err != nil {
			return fmt.Errorf("marshal commodity codes for topic %s: %w", topic.Code, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO research_topic
				(code, job_code, branch_id, category, name, industry_index_code,
				 commodity_codes_json, focus_prompt, driver_mode, spread_formula, config_json, enabled, sort_order)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '{}', 1, ?)
		`, topic.Code, topic.JobCode, topic.BranchID, topic.Category, topic.Name,
			topic.IndustryIndex, string(codes), topic.FocusPrompt, topic.DriverMode, topic.SpreadFormula, topic.SortOrder); err != nil {
			return fmt.Errorf("seed research topic %s: %w", topic.Code, err)
		}

		// 仅对从旧 topic_* 架构迁来的未改造行做一次性平滑升级，保留运维后续手工改写。
		if _, err := tx.ExecContext(ctx, `
			UPDATE research_topic
			   SET job_code = ?,
			       category = ?,
			       name = ?,
			       industry_index_code = ?,
			       commodity_codes_json = ?,
			       focus_prompt = ?,
			       driver_mode = ?,
			       spread_formula = ?,
			       sort_order = ?,
			       updated_at = datetime('now')
			 WHERE code = ? AND job_code LIKE 'topic_%'
		`, topic.JobCode, topic.Category, topic.Name, topic.IndustryIndex, string(codes),
			topic.FocusPrompt, topic.DriverMode, topic.SpreadFormula, topic.SortOrder, topic.Code); err != nil {
			return fmt.Errorf("upgrade legacy topic %s: %w", topic.Code, err)
		}
	}

	// 4. 幂等写入标的并回填角色分层。
	for _, symbol := range topicSymbolSeeds() {
		tradable := 0
		if symbol.Tradable {
			tradable = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO research_topic_symbol
				(topic_code, symbol_code, symbol_name, industry_code, anchor_type, anchor_note, chain_role, tradable, sort_order)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, symbol.TopicCode, symbol.SymbolCode, symbol.SymbolName, symbol.Industry,
			symbol.AnchorType, symbol.AnchorNote, symbol.ChainRole, tradable, symbol.SortOrder); err != nil {
			return fmt.Errorf("seed topic symbol %s/%s: %w", symbol.TopicCode, symbol.SymbolCode, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE research_topic_symbol
			   SET chain_role = ?, sort_order = ?
			 WHERE topic_code = ? AND symbol_code = ? AND (chain_role = '' OR chain_role = 'integrated_leader')
		`, symbol.ChainRole, symbol.SortOrder, symbol.TopicCode, symbol.SymbolCode); err != nil {
			return fmt.Errorf("backfill chain role %s/%s: %w", symbol.TopicCode, symbol.SymbolCode, err)
		}
	}
	return nil
}
