// 全局行情弹窗状态：任何业务页面都能按标的代码打开同一个只读弹窗。
// 只读：不写库、不改变历史数据；旧页面过渡期内继续可用。
import { reactive } from "vue";
import type { DrawerTarget } from "../components/MarketDrawer.vue";

export const marketDrawer = reactive<{ open: boolean; target: DrawerTarget | null }>({
  open: false,
  target: null,
});

export function openMarketDrawer(target: DrawerTarget): void {
  marketDrawer.target = target;
  marketDrawer.open = true;
}

export function closeMarketDrawer(): void {
  marketDrawer.open = false;
}

/** 从证据引用（market_bar:CODE:DATE）或代码字符串打开弹窗。 */
export function openMarketFromRef(ref: string, name?: string): boolean {
  const match = /^market_bar:([A-Za-z0-9._-]+):/u.exec(ref);
  if (!match) return false;
  openMarketDrawer({ code: match[1]!, name: name ?? match[1]!, kind: "auto" });
  return true;
}
