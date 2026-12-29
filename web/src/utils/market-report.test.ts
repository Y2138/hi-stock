// 大盘页读模型：同一套渲染消费 v1 快照结论和 2.0 conclusion；
// partial 有报告要展示、失败号无报告只显示状态；大盘不发快照请求。
import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import {
  factOfDetail, marketAsOf, mainScenario, materialGapsOf, reportNotes, reportOfDetail, snapshotPartRequest, viewingFailed,
  studyFor, type StudyNote, type MarketRunDetail,
} from "./market-report.js";

it('研究取舍仅跟随同标的、同口径的有记录样本，保留覆盖不足', () => {
  const note: StudyNote = { hypothesis: '回踩后修复', counter: '样本较少', decision: '待核', reason: '继续观察',
    window: { code: '000001.SH', basis: '指数未复权日线', first: '2026-12-01', last: '2026-12-03', rows: 2, requested: 30 } };
  const {code, basis} = note.window;
  expect(studyFor(note, code, basis)).toEqual(note);
  expect(studyFor(undefined, code, basis)).toBeNull();
  expect(studyFor(note, '000300.SH', basis)).toBeNull();
  expect(studyFor(note, code, '个股前复权日线')).toBeNull();
  expect(studyFor({...note, counter: ' '}, code, basis)).toBeNull();
  expect(studyFor({...note, window: {...note.window, rows: 31}}, code, basis)).toBeNull();
});

const v1: MarketRunDetail = {
  run: {
    run_id: "9001", status: "success", target_date: "2026-12-03",
    session_phase: "postclose", analysis_at: "2026-12-03T07:50:00.000Z", formal: false,
  },
  snapshot: { as_of: "2026-12-03T07:00:00.000Z", captured_at: "2026-12-03T07:50:00.000Z",
    session_phase: "postclose", complete: true, digest: "d", gaps: [] },
  facts: [
    { code: "000001.SH", name: "上证指数", open: 1, high: 2, low: 0.5, close: 3664.02, return_pct: 0.8 },
  ],
  result: {
    kind: "postclose", commentary_json: { summary: "v1 盘面", findings: [], invalidation: "改判", gaps: [] },
    indices_json: [{ index_code: "000001.SH", trend_summary: "v1 走势", scenarios: [{ key: "base", probability: 50, path_hint: "整理", invalidation: "破位" }] }],
    recap_json: { formal: false, for_date: "2026-12-04" }, gaps_json: [],
  },
};

const evidence: MarketRunDetail = {
  run: {
    run_id: "9002", status: "success", target_date: "2026-12-03",
    session_phase: "postclose", analysis_at: "2026-12-03T09:00:00.000Z", formal: false, gaps: [],
  },
  conclusion: {
    commentary: { summary: "2.0 盘面", findings: [], invalidation: "改判", gaps: ["缺 30m 分时"] },
    indices: [{ index_code: "000001.SH", trend_summary: "2.0 走势", scenarios: [{ key: "base", probability: 55, path_hint: "整理", invalidation: "破位" }] }],
    as_of: "2026-12-03T15:00:00+08:00",
    for_date: "2026-12-04",
    index_values: [{ code: "000001.SH", name: "上证指数", close: 3664.02, prev_close: 3655, return_pct: 0.25 }],
    gaps: ["缺 30m 分时"],
  },
};

describe("大盘报告归一化", () => {
  it('按最高概率选择主情景，同概率保留基准，不修改原数组',()=>{
    const base=evidence.conclusion!.indices[0]!.scenarios[0]!;
    const strong={...base,key:'bull',probability:60,title:'放量突破'};
    expect(mainScenario([base,strong])?.title).toBe('放量突破');
    expect(mainScenario([{...strong,probability:base.probability},base])?.key).toBe('base');
    expect(mainScenario([])).toBeUndefined();
  });
  it('盘前报告使用原行情时点，未发布的回执不获得正式资格',()=>{
    const report={...reportOfDetail(evidence)!,snapshot:{as_of:'2026-12-02T07:00:00Z'}};
    expect(marketAsOf({report,run:evidence.run,market_as_of:'2026-12-03T01:05:00Z'})).toBe(report.snapshot.as_of);
    expect(reportOfDetail({...evidence,unpublished:true,run:{...evidence.run,status:'partial',formal:true}})?.formal).toBe(false);
  });
  it("正式发布不降级；午间仅使用整段汇总的开高低", () => {
    const run = { ...evidence.run, formal: true };
    expect(reportOfDetail({ ...evidence, run })?.artifact_class).toBe('formal');
    for (const freq of ['30m', 'morning']) {
      const index_values = [{ ...evidence.conclusion!.index_values[0]!, freq, open: 10, high: 12, low: 9 }];
      const report = reportOfDetail({ run: { ...run, session_phase: 'intraday' }, conclusion: { ...evidence.conclusion!, index_values } })!;
      expect(report.formal).toBe(false);
      expect(report.facts[0]?.open).toBe(freq === 'morning' ? 10 : null);
      expect(report.facts[0]?.high).toBe(freq === 'morning' ? 12 : null);
      expect(report.facts[0]?.low).toBe(freq === 'morning' ? 9 : null);
    }
  });

  it("v1 运行：按原结论、快照时点和事实数字回读", () => {
    const report = reportOfDetail(v1)!;
    expect(report.commentary?.summary).toBe("v1 盘面");
    expect(report.indices?.[0]?.scenarios[0]?.probability).toBe(50);
    expect(report.for_date).toBe("2026-12-04");
    expect(marketAsOf(v1)).toBe("2026-12-03T07:00:00.000Z");
    expect(factOfDetail(v1, "000001.SH")?.close).toBe(3664.02);
    expect(viewingFailed("success", true)).toBe(false);
  });

  it("2.0 运行：消费 conclusion 的结论、行情截至、适用日和缺项", () => {
    const report = reportOfDetail(evidence)!;
    expect(report.commentary?.summary).toBe("2.0 盘面");
    expect(report.indices?.[0]?.scenarios[0]?.probability).toBe(55);
    expect(report.gaps).toEqual(["缺 30m 分时"]);
    expect(report.as_of).toBe("2026-12-03T15:00:00+08:00");
    expect(marketAsOf(evidence)).toBe("2026-12-03T15:00:00+08:00");
    expect(factOfDetail(evidence, "000001.SH")?.prev_close).toBe(3655);
  });

  it("partial 有报告：必须展示内容并标部分成功，不能当失败隐藏", () => {
    const partial: MarketRunDetail = {
      ...evidence,
      run: { ...evidence.run, status: "partial" },
    };
    expect(reportOfDetail(partial)).not.toBeNull();
    expect(viewingFailed("partial", true)).toBe(false);
    expect(reportOfDetail(partial)!.gaps).toEqual(["缺 30m 分时"]);
  });

  it("失败/在途无报告：只显示该号状态，不拿默认成功项冒充", () => {
    const failed: MarketRunDetail = {
      run: { run_id: "9003", status: "failed", target_date: "2026-12-03", session_phase: "postclose",
        analysis_at: "2026-12-03T09:00:00.000Z", formal: false, gaps: ["证据不足"] },
      conclusion: { commentary: null, indices: [], as_of: null, for_date: null, index_values: [], gaps: ["证据不足"] },
    };
    expect(reportOfDetail(failed)).toBeNull();
    expect(viewingFailed(failed.run.status, false)).toBe(true);
    expect(viewingFailed("running", false)).toBe(true);
    expect(viewingFailed("partial", false)).toBe(true);
    expect(viewingFailed("success", false)).toBe(false);
  });

  it("关键缺项默认合并去重：报告 gaps 与盘面 gaps 只出一份", () => {
    const report = {
      ...reportOfDetail(evidence)!,
      gaps: ["广度覆盖不足", "缺 30m 分时"],
      commentary: { summary: "盘面", findings: [], invalidation: "改判", gaps: ["缺 30m 分时"] },
    };
    expect(materialGapsOf(report)).toEqual(["广度覆盖不足", "缺 30m 分时"]);
  });

  it('仅将盘中纯未来时段说明移出关键缺项，保留混合句和盘后缺项', () => {
    const future = '13:30之后的行情、全天成交额与收盘价尚未发生，不在本解读范围';
    const mixed = '收盘价尚未发生，但今日首段成交额缺失';
    const r = { ...reportOfDetail(evidence)!, commentary: null, gaps: [future, mixed] };
    expect(reportNotes({ ...r, kind: 'intraday' })).toEqual({ scope: [future], gaps: [mixed] });
    expect(materialGapsOf(r)).toEqual([future, mixed]);
  });

  it("没有记录的数字保持缺失，不用今天行情回填", () => {
    expect(factOfDetail(evidence, "399006.SZ")).toBeUndefined();
    const report = reportOfDetail({ ...evidence, conclusion: { ...evidence.conclusion!, index_values: [] } })!;
    expect(report.facts).toEqual([]);
  });
});

describe("大盘快照请求门禁", () => {
  it("showSnapshot=false 时不构造快照请求；默认板块仍可请求", () => {
    expect(snapshotPartRequest(false, 9, "indices")).toBeNull();
    expect(snapshotPartRequest(false, null, "indices")).toBeNull();
    expect(snapshotPartRequest(true, 9, "indices")).toContain("/api/workbench/analysis/snapshots/9?part=indices");
  });

  it("大盘页显式关闭快照入口，时点组件按 opt-out 隐藏按钮/抽屉", () => {
    const view = readFileSync("web/src/views/ExpectationView.vue", "utf8");
    const points = readFileSync("web/src/components/AnalysisTimePoints.vue", "utf8");
    expect(view).toContain(':show-snapshot="false"');
    // 门禁已按 data_mode 收紧（2.0 无快照入口），同时保留 opt-out 早退；
    // 断言行为等价的实现条件，而不是某段旧写法。
    expect(points).toContain("snapshotAvailable");
    expect(points).toContain("props.showSnapshot");
    expect(points).toContain("isEvidenceMode");
    expect(points).toContain("if (!props.showSnapshot) return;");
  });
});
