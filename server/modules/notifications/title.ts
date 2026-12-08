// 通知标题的统一口径：名称优先、代码次要。
// 飞书卡片标题与邮件主题都从这里出，避免两个渠道各拼一套。
export interface TitleSubject {
  code: string;
  name: string | null;
}

/**
 * 标题：有且只有一个标的时用「名称｜任务名」，名称缺才退回代码；
 * 多标的或无标的沿用任务名，不去拼一串代码。
 */
export function buildNotificationTitle(input: { runName: string; subjects: TitleSubject[] }): string {
  const unique = dedupeSubjects(input.subjects);
  if (unique.length !== 1) return input.runName;
  const subject = unique[0]!;
  const label = subject.name?.trim() || subject.code;
  return `${label}｜${input.runName}`;
}

export function dedupeSubjects(subjects: TitleSubject[]): TitleSubject[] {
  const seen = new Map<string, TitleSubject>();
  for (const subject of subjects) {
    const code = subject.code.trim();
    if (!code || seen.has(code)) continue;
    seen.set(code, { code, name: subject.name?.trim() || null });
  }
  return [...seen.values()];
}

/**
 * 报告正文里的标的标题：名称优先、代码次要。
 * 名称只从已存目录或固定指数表取；两处都没有就只写代码，不编名字。
 */
export function subjectHeading(subject: TitleSubject, fixedName?: string | null): string {
  const name = subject.name?.trim() || fixedName?.trim();
  return name ? `${name}（${subject.code}）` : subject.code;
}
