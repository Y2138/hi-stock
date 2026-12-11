# 工作台表单组件

规范来源：仓库根 [`DESIGN.md`](../../../../DESIGN.md) §4.6（按钮、输入、徽标、焦点）与 §6（交互）。
页面里的表单交互一律用这里的组件，**不要在页面里直接写 `<select>`、`<input type="date">`、`<input type="checkbox">`、`<input type="radio">`**：原生控件在明暗两套主题下无法统一尺寸、焦点环和键盘行为。

## 组件清单

| 组件 | 用途 | 主要 props / 事件 | 键盘与无障碍 |
| --- | --- | --- | --- |
| `UiSelect.vue` | 单选下拉（协议、状态、分支、排序等） | `modelValue: string`、`options: {label,value}[]`、`disabled`、`required`；`change` | 回车/空格展开，方向键移动，输入法字母跳转，Esc 关闭并回焦；ARIA 由 reka-ui listbox 提供 |
| `UiDatePicker.vue` | 分析日期选择（日粒度） | `modelValue`（`YYYY-MM-DD`）、`max`、`disabled` | 回车展开日历，方向键换日、PageUp/PageDown 换月，Esc 关闭回焦 |
| `UiTimePicker.vue` | 时刻选择（cron 时分） | `modelValue`（`HH:MM`） | 由两个 `UiSelect` 组成，行为同上 |
| `UiModelPicker.vue` | 模型选择（含空值项） | `options`、`emptyLabel` | 同上，空值项用于「未绑定」 |
| `UiCheckbox.vue` | 勾选（含开关语义的单选） | `modelValue: boolean`、`disabled` | 空格切换，焦点环 `--hs-accent` |
| `UiInput.vue` | 单行/多行文本与数字 | `type`（text/number/search）、`multiline`，其余属性透传 | 原生输入语义，样式由 `.control` 统一 |
| `UiInstrumentSearch.vue` | 标的搜索（代码/名称） | `existing`、`canWrite`、`busy`；`choose` | 上下键在候选间移动，回车选中，Esc 取消 |
| `UiConfirmAction.vue` | 需要二次确认的破坏性动作 | `label`、`title`、`description`、`disabled`；`confirm` | 打开后焦点进确认按钮，Esc 取消并回原焦点 |
| `UiRadioGroup.vue` | 互斥单选（如冲突提案的处理策略） | `modelValue: string`、`options: {label,value}[]`、`name`（组标签）、`disabled`；`update:modelValue` | 方向键在选项间移动并即时选中，空格选中；ARIA 由 reka-ui radiogroup 提供 |

## 约定

- 视觉只用 `web/src/theme.css` 的 `--hs-*` 令牌；组件里不写十六进制色值，也不为暗色另写一套样式。
- 触发控件统一 `class="control"`（高度 36px、`--hs-bg-inset` 底、`--hs-border-strong` 边、焦点 `--hs-accent`）。
- 禁用态用 `disabled`，不要只靠降低透明度假装禁用；只读实例的写操作在页面层先判 `can_write`。
- 新增组件先确认现有 8 个覆盖不了，再按同一套 props（`modelValue` / `update:modelValue`）落地，并在本表补一行。
