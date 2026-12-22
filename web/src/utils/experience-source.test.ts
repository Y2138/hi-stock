import { describe, expect, it } from "vitest";
import type { Experience } from "../api/experiences";
import { experienceSourceText } from "./experience-source";

const source = (patch: Partial<Experience> = {}) =>
  experienceSourceText({ source_type: "", source_label: "", review_ref: null, ...patch });

describe("经验来源", () => {
  it("显示盘后复盘和用户填写的观点出处，不依赖正式复盘定位符", () => {
    expect(source({ source_type: "recap", source_label: "盘后复盘" })).toBe("盘后复盘");
    expect(source({ source_type: "distill", source_label: "小魔女", review_ref: "recap:12:7" })).toBe("小魔女");
  });
  it("未填的提炼来源按实际默认自研，缺失元信息不称为无来源", () => {
    expect(source({ source_type: "distill", source_label: "" })).toBe("自研复盘");
    expect(source({ review_ref: "recap:12:7" })).toBe("来源未记录");
    expect(source()).toBe("来源未记录");
  });
});
