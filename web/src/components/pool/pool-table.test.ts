import { describe, expect, it } from "vitest";
import { buildRows, day, preparation, removeDescription, removeNotice, sourceSort, type PoolItem, type Source } from "./pool-table";

function src(partial: Partial<Source>): Source {
  return {
    id: "e1", agent_id: "agent-a", agent_version_id: "v1", agent_version_no: 1, source_run_id: "r1",
    source_ref: "ref", entry_date: "2026-01-01", status: "active", review_owner: "source_agent",
    board_code: null, board_name: "有色金属", evidence: "锚点1", invalidation: null,
    evidence_detail: null, invalidated_reason: null, updated_at: "2026-01-01T00:00:00Z",
    ...partial,
  };
}
function poolItem(code: string, name: string, sources: Source[]): PoolItem {
  return { instrument_code: code, instrument_name: name, status: "active", review_owner: "", sources, updated_at: "" };
}

describe("sourceSort", () => {
  it("介入日晚的在前，同日按 id 数字序倒排", () => {
    const a = src({ id: "2", entry_date: "2026-01-01" });
    const b = src({ id: "10", entry_date: "2026-01-01" });
    const c = src({ id: "1", entry_date: "2026-02-01" });
    expect([a, b, c].sort(sourceSort).map((s) => s.id)).toEqual(["1", "10", "2"]);
  });
});

describe("buildRows", () => {
  const detailOfDay = (d: string) => ({ reason: null, key_metrics: [], entry: { for_date: d, status: "持仓", price_zone: null, condition: "", invalidation: "" }, evidence_refs: [], missing: [] });
  const activeA = src({ id: "a1", agent_id: "agent-a", evidence_detail: detailOfDay("2026-01-05") });
  const oldA = src({ id: "a0", agent_id: "agent-a", status: "invalidated" });
  const activeB = src({ id: "b1", agent_id: "agent-b", evidence_detail: detailOfDay("2026-01-03") });
  const reviewB = src({ id: "b2", agent_id: "agent-b", status: "review_required" });
  const items = [poolItem("600000", "浦发银行", [oldA, activeA, activeB]), poolItem("000001", "平安银行", [reviewB])];

  it("按流派过滤，每标的一行，取首个 active 来源，按适用日倒排", () => {
    const rows = buildRows(items, "", "agent-a", "");
    expect(rows.map((r) => r.item.instrument_code)).toEqual(["600000"]);
    expect(rows[0]!.first.id).toBe("a1");
    expect(rows[0]!.groups).toEqual(["agent-a"]);
    expect(day(rows[0]!.first)).toBe("2026-01-05");
    expect(buildRows(items, "", "agent-b", "").map((r) => [r.item.instrument_code, r.first.id])).toEqual([["600000", "b1"], ["000001", "b2"]]);
  });
  it("状态过滤只看匹配来源，无匹配的标的不成行", () => {
    expect(buildRows(items, "review_required", "agent-b", "").map((r) => r.item.instrument_code)).toEqual(["000001"]);
    expect(buildRows(items, "active", "agent-a", "").map((r) => r.first.id)).toEqual(["a1"]);
    expect(buildRows(items, "active", "agent-b", "").map((r) => r.first.id)).toEqual(["b1"]);
    expect(buildRows(items, "invalidated", "agent-b", "")).toEqual([]);
  });
  it("搜索匹配名称或代码，并忽略流派过滤", () => {
    expect(buildRows(items, "", "agent-a", "浦发").map((r) => r.item.instrument_code)).toEqual(["600000"]);
    expect(buildRows(items, "", "agent-a", "000001").map((r) => r.item.instrument_code)).toEqual(["000001"]);
    expect(buildRows(items, "", "agent-a", "没有这只")).toEqual([]);
  });
  it("流派为空即全部流派：首屏看全当前状态下的标的，行内列出它的全部流派", () => {
    // 行的展示口径沿用原规则：当前状态下的来源排序后取首个 active（同日按 id 倒排）
    expect(buildRows(items, "", "", "").map((r) => [r.item.instrument_code, r.first.id, r.groups]))
      .toEqual([["600000", "b1", ["agent-b", "agent-a"]], ["000001", "b2", ["agent-b"]]]);
    // 状态过滤在全部流派下同样生效
    expect(buildRows(items, "active", "", "").map((r) => r.item.instrument_code)).toEqual(["600000"]);
    expect(buildRows(items, "review_required", "", "").map((r) => r.item.instrument_code)).toEqual(["000001"]);
  });
});

describe('关注池交易准备',()=>{
  const now=new Date('2026-12-22T10:31:00+08:00');
  const plan = {kind:'entry_plan',run_id:'91',for_date:'2026-12-22',decision:'ready',condition:'放量确认',invalidation:'跌破支撑',setup:'breakout',price_zone:'10-11',stop_price:9} as const;
  const check = {kind:'entry_check',phase:'intraday',code:'600001.SH',day:'2026-12-22',eligible:true,decision:'observe',price:10,quote_at:'2026-12-22T10:30:00+08:00',run_id:'92',plan_run_id:'91'} as const;
  const label=(props:Partial<Source>)=>preparation(src({preparation:plan,check,...props}),now).label;
  it('按同来源计划区间、方向和风险位区分六类，边界包含在内',()=>{
    expect([9,9.5,9.9,10,11,11.01].map(price=>label({check:{...check,price}}))).toEqual(['逻辑失效待核','等待突破','接近买点','进入买点区','进入买点区','已错过买点']);
    expect(label({preparation:{...plan,setup:'pullback'},check:{...check,price:11.3}})).toBe('等待回踩');
    expect(label({preparation:{kind:'entry_review',run_id:'93',day:check.day,decision:'retire',reason:'原逻辑被否定'}})).toBe('逻辑失效待核');
  });
  it('缺区间、错版、过期、未来或受阻行情不判断入区',()=>{
    expect(label({preparation:{...plan,price_zone:'10-11或12'}})).toBe('区间待核');
    expect(label({preparation:{...plan,for_date:'2026-12-23'}})).toBe('待开盘核价');
    for (const bad of [{plan_run_id:'90'},{eligible:false},{decision:'blocked' as const},{quote_at:''},{quote_at:'2026-12-22T10:28:00+08:00'},{quote_at:'2026-12-22T10:32:00+08:00'}]) {
      expect(label({check:{...check,...bad}})).toBe('待核价');
    }
    expect(preparation(src({check,preparation:plan}),new Date('2026-12-22T15:00:00+08:00')).label).toContain('历史计划');
  });
  it('已续计划的老来源排在缺少计划的新来源前，流派筛选不串用',()=>{
    const old=src({id:'1',check,preparation:plan}), fresh=src({id:'2',agent_id:'other'});
    const items=[poolItem(check.code,'标的',[fresh,old])];
    expect(buildRows(items,'active','','',now)[0]?.first.id).toBe('1');
    expect(buildRows(items,'active','other','',now)[0]?.state.label).toBe('计划待核');
  });
});

describe("手动移除文案", () => {
  it("通知与确认描述写明影响范围、历史保留与重新入池", () => {
    expect(removeNotice("浦发银行", 2)).toBe("已移出浦发银行：2 个来源标为失效，历史可查");
    expect(removeDescription(2)).toBe("将把该标的的 2 个未失效来源全部标为失效（原因：用户手动移除），历史保留可查；之后板块分析再次选中时会重新入池。");
  });
});
