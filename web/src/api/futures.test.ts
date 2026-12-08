// 期货页纯规则契约（离线）：目录分组与现行/历史主连区分、品种默认入口、区间是日期而非固定根数、
// 涨跌只在前一根收盘有效时计算、行情较旧的判定、稳定深链、报价单位。样本按正式目录的形态改写，均为合成数据。
import { describe, expect, it } from "vitest";
import {
  buildProducts, changesByDate, defaultContractCode, futuresDeepLink, isIndexSeries, productName, quoteOf,
  quoteUnitSuffix, rangeDates, seriesLabel, seriesOf, staleBarDate,
  type FuturesBar, type FuturesCatalog, type FuturesContractRow, type FuturesTab,
} from "./futures.js";

function contract(overrides: Partial<FuturesContractRow> & { code: string }): FuturesContractRow {
  const listed = !overrides.code.endsWith("ZL.SHF");
  return {
    instrument_id: overrides.code, exchange: "SHFE", commodity_code: "CU", contract_kind: listed ? "listed" : "main_continuous",
    // 库内现行写法是六位年月（202701）
    contract_month: overrides.contract_month ?? (listed ? `20${overrides.code.slice(2, 6)}` : null), multiplier: "5", price_unit: "元（人民币）/吨", currency: null,
    last_trade_date: null, source: "hithink_futures", tick_size: "10", listed_date: null, end_date: null,
    external_code: overrides.code, trade_unit: "吨/手", name: listed ? `铜${overrides.code.slice(2, 6)}` : "沪铜主连",
    latest_date: "2026-12-02", ...overrides,
  };
}

const CATALOG: FuturesCatalog = {
  contracts: [
    contract({ code: "CUZL.SHF", name: "沪铜主连" }),
    contract({ code: "CU0", name: "沪铜主力", contract_kind: "main_continuous", contract_month: null, source: "shfe_official", external_code: null, price_unit: null, trade_unit: null, multiplier: null, tick_size: null, latest_date: "2026-11-26" }),
    contract({ code: "CU2602", source: "shfe_official", external_code: null, latest_date: "2026-02-24" }),
    // 旧来源的另一套代码：与 CU2701.SHF 是同一交割月
    contract({ code: "CU2701", source: "shfe_official", external_code: null, latest_date: "2026-11-26" }),
    contract({ code: "CU2701.SHF", latest_date: "2026-12-02" }),
    contract({ code: "CU2612.SHF", latest_date: "2026-11-16" }),
    // 交易所加权序列：来源登记成 listed，月份位是哨兵值，没有最后交易日
    contract({ code: "CU8888.SHF", name: "沪铜加权", contract_month: "208888", last_trade_date: null }),
    contract({ code: "LHZL.DCE", name: "生猪主连", commodity_code: "LH", exchange: "DCE" }),
    contract({ code: "LH2701.DCE", name: "生猪2701", commodity_code: "LH", exchange: "DCE" }),
    contract({ code: "MAZL.CZC", name: "甲醇主连", commodity_code: "MA", exchange: "CZCE" }),
    contract({ code: "NI0", name: "沪镍主力", commodity_code: "NI", contract_kind: "main_continuous", contract_month: null, source: "migration_0097" }),
    contract({ code: "XYZZL.XCE", name: "新品主连", commodity_code: "XYZ" }),
  ],
  coverage: [
    { product_code: "CU", target_date: "2026-12-02", dataset: "daily", status: "ok", expected_count: 12, written_count: 12, latest_date: "2026-12-02", source: "hithink_futures", gaps: [] },
    { product_code: "CU", target_date: "2026-12-02", dataset: "warehouse_warrant", status: "ok", expected_count: null, written_count: 1, latest_date: "2026-12-02", source: "hithink_futures", gaps: ["原始数量单位未披露，不作换算"] },
    { product_code: "LH", target_date: "2026-12-02", dataset: "daily", status: "ok", expected_count: 6, written_count: 6, latest_date: "2026-12-02", source: "hithink_futures", gaps: [] },
  ],
};

describe("期货页 · 目录分组", () => {
  it("按品种分组：现行主连在前、历史主连其后、真实合约按月份新到旧", () => {
    const [cu] = buildProducts(CATALOG);
    expect(cu).toMatchObject({ code: "CU", name: "沪铜", exchange: "SHFE", category: "有色", targetDate: "2026-12-02" });
    expect(cu.currentMain?.code).toBe("CUZL.SHF");
    expect(cu.contracts.map((row) => row.code))
      .toEqual(["CUZL.SHF", "CU0", "CU2701.SHF", "CU2701", "CU2612.SHF", "CU2602", "CU8888.SHF"]);
  });

  it("加权这类非交割序列（月份位 208888）：排在真实合约之后，不冒充真实合约，也不被默认选中", () => {
    const weighted = CATALOG.contracts.find((row) => row.code === "CU8888.SHF")!;
    expect(isIndexSeries(weighted)).toBe(true);
    expect(isIndexSeries(CATALOG.contracts.find((row) => row.code === "CU2701.SHF")!)).toBe(false);
    // 月份位缺失只是未知，不说成指数序列；来源给出四位年月也是真实合约
    expect(isIndexSeries({ contract_kind: "listed", contract_month: null })).toBe(false);
    expect(isIndexSeries({ contract_kind: "listed", contract_month: "2701" })).toBe(false);
    expect(seriesLabel(weighted)).toBe("加权指数（非交割）");
    expect(seriesLabel({ ...weighted, name: "CU8888" })).toBe("非月份合约（非交割）");
    expect(seriesLabel(CATALOG.contracts.find((row) => row.code === "CU2701.SHF")!)).toBe("真实合约 · 202701");
    expect(seriesLabel(CATALOG.contracts[1]!)).toBe("历史主连");
    // 同一交割月的旧来源代码：标出来源，且排在现行来源之后
    expect(seriesLabel(CATALOG.contracts.find((row) => row.code === "CU2701")!)).toBe("真实合约 · 202701 · shfe_official");
    // 没有主连的品种：即使加权序列的日线更新，也只落到真实合约
    const onlyIndex = buildProducts({
      contracts: [
        contract({ code: "RB8888.SHF", name: "螺纹钢加权", commodity_code: "RB", contract_month: "208888", latest_date: "2026-12-02", last_trade_date: null }),
        contract({ code: "RB2701.SHF", commodity_code: "RB", latest_date: "2026-11-30" }),
      ],
      coverage: [],
    });
    expect(defaultContractCode(onlyIndex, "RB", "2026-12-07")).toBe("RB2701.SHF");
  });

  it("主连按来源区分现行与历史：其它来源的连续合约只作历史可核", () => {
    expect(seriesOf(CATALOG.contracts[0]!)).toBe("main_continuous");
    expect(seriesOf(CATALOG.contracts[1]!)).toBe("legacy_continuous");
    expect(seriesOf(CATALOG.contracts.find((row) => row.code === "CU2701.SHF")!)).toBe("listed");
    const products = buildProducts(CATALOG);
    expect(products.find((item) => item.code === "NI")?.currentMain).toBeNull();
    expect(products.find((item) => item.code === "NI")?.contracts.map((row) => seriesOf(row))).toEqual(["legacy_continuous"]);
  });

  it("水位按品种归位；这一批没有记录的品种不说未接入", () => {
    const products = buildProducts(CATALOG);
    expect(Object.keys(products.find((item) => item.code === "CU")!.coverage).sort()).toEqual(["daily", "warehouse_warrant"]);
    const ni = products.find((item) => item.code === "NI")!;
    expect(ni.coverage).toEqual({});
    // 目录里完全没有同步批次时也不编一个批次日
    expect(buildProducts({ contracts: CATALOG.contracts, coverage: [] }).every((item) => item.targetDate === null)).toBe(true);
  });

  it("品种名从连续合约名去掉「主连 / 主力」；去不掉就显示原码", () => {
    expect(productName("CU", [CATALOG.contracts[0]!])).toBe("沪铜");
    expect(productName("NI", [CATALOG.contracts.find((row) => row.code === "NI0")!])).toBe("沪镍");
    expect(productName("PTA", [contract({ code: "TAZL.CZC", name: "PTA主连", commodity_code: "TA", exchange: "CZCE" })])).toBe("PTA");
    expect(productName("XYZ", [contract({ code: "X1", name: "", commodity_code: "XYZ" })])).toBe("XYZ");
    expect(productName("ABC", [])).toBe("ABC");
  });
});

describe("期货页 · 默认入口与区间", () => {
  it("只给品种时落到现行主连；没有主连就取日线最近的未到期真实合约", () => {
    const products = buildProducts(CATALOG);
    expect(defaultContractCode(products, "CU", "2026-12-07")).toBe("CUZL.SHF");
    expect(defaultContractCode(products, "NI", "2026-12-07")).toBeNull();
    expect(defaultContractCode(products, "NOPE", "2026-12-07")).toBeNull();
    const noMain = buildProducts({
      contracts: [
        contract({ code: "RB2611.SHF", latest_date: "2026-11-16", end_date: "2026-11-15" }),
        contract({ code: "RB2701.SHF", latest_date: "2026-12-02" }),
        contract({ code: "RB2705.SHF", latest_date: "2026-11-30" }),
      ],
      coverage: [],
    });
    expect(defaultContractCode(noMain, "CU", "2026-12-07")).toBe("RB2701.SHF");
  });

  it("区间是日期：1 年是往前 366 天的日期区间，不是固定 260 根", () => {
    expect(rangeDates("1Y", "2026-12-07")).toEqual({ start: "2025-12-06", end: "2026-12-07" });
    expect(rangeDates("1M", "2026-12-07")).toEqual({ start: "2026-11-07", end: "2026-12-07" });
    // 跨闰日按真实日历回退
    expect(rangeDates("3M", "2026-03-01")).toEqual({ start: "2025-11-29", end: "2026-03-01" });
  });
});

function bar(date: string, close: number | null, overrides: Partial<FuturesBar> = {}): FuturesBar {
  return {
    bar_date: date, open: close === null ? null : close - 1, high: close === null ? null : close + 5,
    low: close === null ? null : close - 5, close, volume: 100, turnover: null, open_interest: null,
    settlement: null, prev_settlement: null, adjustment: "none", channel: "hithink_futures", fetched_at: null, ...overrides,
  };
}

describe("期货页 · 行情摘要", () => {
  it("涨跌只在前一根收盘有效时计算；前收缺就不算，空值不变零", () => {
    expect(quoteOf([bar("2026-12-01", 73000), bar("2026-12-02", 73470)])).toMatchObject({
      changeAbs: 470, changePct: 0.64,
    });
    expect(quoteOf([bar("2026-12-02", 73470)]).changePct).toBeNull();
    expect(quoteOf([bar("2026-12-01", null), bar("2026-12-02", 73470)])).toMatchObject({ changeAbs: null, changePct: null });
    expect(quoteOf([bar("2026-12-01", 0), bar("2026-12-02", 73470)]).changePct).toBeNull();
    expect(quoteOf([]).latest).toBeNull();
  });

  it("明细每行相对前一根收盘：区间第一根没有前收", () => {
    const changes = changesByDate([bar("2026-11-30", 100), bar("2026-12-01", 101), bar("2026-12-02", 99)]);
    expect([...changes]).toEqual([["2026-11-30", null], ["2026-12-01", 1], ["2026-12-02", -1.98]]);
  });

  it("行情较旧：合约最新日线早于这一批日线水位或批次目标日才提示", () => {
    const tab = {
      contract: { latest_bar_date: "2026-11-26" },
      coverage: { target_date: "2026-12-02", rows: [{ dataset: "daily", latest_date: "2026-12-02" }] },
    } as unknown as FuturesTab;
    expect(staleBarDate(tab)).toEqual({ latest: "2026-11-26", expected: "2026-12-02" });
    expect(staleBarDate({ ...tab, contract: { ...tab.contract, latest_bar_date: "2026-12-02" } } as unknown as FuturesTab)).toBeNull();
    expect(staleBarDate({ ...tab, contract: { ...tab.contract, latest_bar_date: null } } as unknown as FuturesTab)).toBeNull();
    // 这一批没有该品种日线水位：退到批次目标日比较
    const noDaily = {
      contract: { latest_bar_date: "2026-11-26" }, coverage: { target_date: "2026-12-02", rows: [] },
    } as unknown as FuturesTab;
    expect(staleBarDate(noDaily)).toEqual({ latest: "2026-11-26", expected: "2026-12-02" });
    expect(staleBarDate(null)).toBeNull();
  });
});

describe("期货页 · 深链", () => {
  it("把品种、合约、区间与页签写进地址；默认页签不占位", () => {
    expect(futuresDeepLink("http://127.0.0.1:8899", { product: "CU", code: "CUZL.SHF", range: "1Y", tab: "receipts" }))
      .toBe("http://127.0.0.1:8899/futures?product=CU&code=CUZL.SHF&range=1Y&tab=receipts");
    expect(futuresDeepLink("http://127.0.0.1:8899", { product: null, code: "CU2701.SHF", range: "3M", tab: "daily" }))
      .toBe("http://127.0.0.1:8899/futures?code=CU2701.SHF&range=3M");
  });
});

describe("期货页 · 报价单位", () => {
  it("图表单位取自所选合约的元数据（只取计价对象后缀），没有元数据就空着，不写死「元」", () => {
    expect(quoteUnitSuffix("元（人民币）/吨")).toBe("/吨");
    expect(quoteUnitSuffix("元(人民币)/桶")).toBe("/桶");
    expect(quoteUnitSuffix("元/克")).toBe("/克");
    expect(quoteUnitSuffix(" 元（人民币） / 吨 ")).toBe("/吨");
    // 读不出计价单位就不猜，也不硬塞「元」
    expect(quoteUnitSuffix(null)).toBe("");
    expect(quoteUnitSuffix("")).toBe("");
    expect(quoteUnitSuffix("USD/吨")).toBe("USD/吨");
  });
});
