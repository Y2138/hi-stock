import type { Experience } from "../api/experiences";

type SourceFields = Pick<Experience, "source_type" | "source_label" | "review_ref">;

/** 展示观点出处；正式复盘产物定位符不是观点来源，未知时不能推断为自研。 */
export function experienceSourceText(item: SourceFields): string {
  const label = item.source_label?.trim();
  if (label) return label;
  if (item.source_type === "recap") return "盘后复盘";
  if (item.source_type === "manual") return "用户填写";
  if (item.source_type === "distill") return "自研复盘";
  return "来源未记录";
}
