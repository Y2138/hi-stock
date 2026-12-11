<script setup lang="ts">
// 右侧抽屉（DESIGN.md §4.8）：列表页点行打开详情并就地操作。
// 只负责外壳：遮罩、焦点、Esc、滚动锁、开合动效与固定抬头；三层内容由使用方经插槽放入。
// 使用方用 v-if 控制：关闭请求先走离场动画，动画结束才发出 close，使用方据此卸载（迟到回包也随之丢弃）。
import { nextTick, onBeforeUnmount, onMounted, ref, useId } from 'vue';

defineProps<{
  /** 抬头标题：标的名或模块名。 */
  title: string;
  /** 标题右侧的等宽副标，如标的代码。 */
  subtitle?: string;
  /**
   * 叠层抽屉：在关注池 / 自选研究等已有抽屉之上再打开时置 true。
   * 遮罩 z-index 抬到 55（普通抽屉 50、行情弹窗 60），保证叠在上面而不是被压住。
   */
  elevated?: boolean;
}>();
const emit = defineEmits<{ close: [] }>();

const titleId = useId();
const dialogEl = ref<HTMLElement | null>(null);
const headingEl = ref<HTMLElement | null>(null);
const backdropEl = ref<HTMLElement | null>(null);
let previousFocus: HTMLElement | null = null;
let previousOverflow = '';
/** 离场进行中：期间忽略重复的关闭请求，动画不被截断，也不重复通知使用方。 */
const leaving = ref(false);
let disposed = false;

/**
 * 关闭：先播离场动画，动画结束才通知使用方卸载。
 * 使用方仍以 v-if 控制，所以动画期间组件还在，抽屉里的内容保持完整，不会先变空白再消失。
 * 离场走 <Transition> 的 hs-drawer-leave 类；reduced-motion 下直接关闭。
 */
function requestClose(): void {
  if (leaving.value || disposed) return;
  if (!backdropEl.value || window.matchMedia('(prefers-reduced-motion: reduce)').matches) {
    emit('close');
    return;
  }
  leaving.value = true;
}

/** 离场过渡播完（after-leave）才通知使用方卸载。 */
function onAfterLeave(): void {
  if (disposed) return;
  leaving.value = false;
  emit('close');
}

/** 供使用方在代码里关闭（例如移除成功后）：与点关闭按钮走同一段离场动画。 */
defineExpose({ close: requestClose });

function onDocumentKeydown(event: KeyboardEvent): void {
  // 焦点不在抽屉里，说明上面还叠着别的层（行情弹窗、二次确认、下拉），Esc 交给那一层。
  if (event.key !== 'Escape' || !dialogEl.value?.contains(document.activeElement)) return;
  event.stopPropagation();
  requestClose();
}

function onKeydown(event: KeyboardEvent): void {
  if (event.key !== 'Tab' || !dialogEl.value) return;
  const focusable = [...dialogEl.value.querySelectorAll<HTMLElement>(
    'button, [href], input, select, textarea, [tabindex]:not([tabindex="-1"])',
  )].filter((el) => !el.matches(':disabled') && el.getClientRects().length > 0);
  if (focusable.length === 0) return;
  const first = focusable[0]!;
  const last = focusable[focusable.length - 1]!;
  if (!event.shiftKey && document.activeElement === last) {
    event.preventDefault();
    first.focus();
  } else if (event.shiftKey && document.activeElement === first) {
    event.preventDefault();
    last.focus();
  }
}

function unlock(): void {
  document.removeEventListener('keydown', onDocumentKeydown, true);
  // 只在抽屉自己关闭时恢复；叠层（行情弹窗）关闭时清掉的 overflow 不在这里被误当成初值。
  // 上面还压着没关的叠层抽屉时不要解锁，否则底层遮罩下的页面会重新滚动。
  if (Number(document.documentElement.dataset.sdDepth ?? 0) <= 0) document.body.style.overflow = previousOverflow;
  if (previousFocus?.isConnected) previousFocus.focus({ preventScroll: true });
}

onMounted(async () => {
  previousFocus = document.activeElement as HTMLElement | null;
  previousOverflow = document.body.style.overflow;
  document.body.style.overflow = 'hidden';
  document.addEventListener('keydown', onDocumentKeydown, true);
  // 本层已挂载：下层的滚动锁不再算数（下层卸载时据此跳过恢复）
  document.documentElement.dataset.sdDepth = String(Number(document.documentElement.dataset.sdDepth ?? 0) + 1);
  await nextTick();
  headingEl.value?.focus({ preventScroll: true });
});

onBeforeUnmount(() => {
  // 使用方自行卸载（例如路由切换）时离场动画可能还在途中：标记已释放，不再回传 close
  disposed = true;
  const depth = Number(document.documentElement.dataset.sdDepth ?? 0) - 1;
  document.documentElement.dataset.sdDepth = String(Math.max(depth, 0));
  unlock();
});
</script>

<template>
  <!-- 开合动效：遮罩淡入与面板自右侧 24px 滑入同步 240ms（DESIGN.md §6.3）。
       离场走 hs-drawer-leave 类，过渡结束 after-leave 才通知使用方卸载，抽屉内容不会先变空白。 -->
  <Teleport to="body">
    <Transition name="hs-drawer" appear @after-leave="onAfterLeave">
      <div
        v-if="!leaving"
        ref="backdropEl"
        class="sd-backdrop"
        :class="{ 'is-elevated': elevated }"
        @click.self="requestClose"
        @wheel.self.prevent
        @touchmove.self.prevent
      >
        <!-- tabindex=-1：点到不可聚焦的文字时焦点落回抽屉本身，Esc 仍然关闭抽屉 -->
        <section
          ref="dialogEl"
          class="sd"
          role="dialog"
          aria-modal="true"
          :aria-labelledby="titleId"
          tabindex="-1"
          @keydown="onKeydown"
        >
          <header class="sd-head">
            <div class="sd-heading">
              <h2 :id="titleId" ref="headingEl" tabindex="-1">{{ title }}</h2>
              <code v-if="subtitle" class="sd-code">{{ subtitle }}</code>
            </div>
            <div class="sd-meta"><slot name="meta" /></div>
            <button type="button" class="btn ghost small sd-close" aria-label="关闭详情" @click="requestClose">关闭</button>
          </header>
          <div class="sd-body"><slot /></div>
          <footer v-if="$slots.footer" class="sd-foot"><slot name="footer" /></footer>
        </section>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
/* 层级：高于手机侧栏（40），低于行情弹窗与二次确认（60/61）、下拉与日历（100） */
.sd-backdrop {
  position: fixed;
  inset: 0;
  z-index: 50;
  overflow: hidden;
  background: var(--hs-scrim);
  display: flex;
  justify-content: flex-end;
}
/* 叠层抽屉：高于普通抽屉（50），低于行情弹窗与二次确认（60/61）、下拉与日历（100） */
.sd-backdrop.is-elevated { z-index: 55; }
.sd {
  width: min(560px, 92vw);
  height: 100%;
  display: flex;
  flex-direction: column;
  min-width: 0;
  background: var(--hs-bg-surface);
  border-left: 1px solid var(--hs-border-strong);
  box-shadow: var(--hs-shadow);
}
/* 入场：遮罩淡入 + 面板自右侧 24px 处滑入，240ms 同步完成（DESIGN.md §6.3）。
   离场：同一段过渡反向收放，面板不整块滑出屏幕，避免文字与背景叠影。 */
.hs-drawer-enter-active,
.hs-drawer-leave-active {
  transition: opacity var(--hs-dur-panel) var(--hs-ease-out), background-color var(--hs-dur-panel) var(--hs-ease-out);
}
.hs-drawer-enter-active .sd,
.hs-drawer-leave-active .sd {
  transition: transform var(--hs-dur-panel) var(--hs-ease-out), opacity var(--hs-dur-panel) var(--hs-ease-out);
}
.hs-drawer-enter-from,
.hs-drawer-leave-to { background-color: transparent; opacity: 0; }
.hs-drawer-enter-from .sd,
.hs-drawer-leave-to .sd { transform: translateX(24px); opacity: 0; }
.sd-head {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto auto;
  align-items: center;
  gap: 10px;
  padding: 14px 18px;
  border-bottom: 1px solid var(--hs-border-subtle);
}
.sd-heading { display: flex; align-items: baseline; gap: 10px; flex-wrap: wrap; min-width: 0; }
.sd-heading h2 { margin: 0; font-size: 16px; line-height: 1.35; font-weight: 700; letter-spacing: -0.01em; color: var(--hs-text-primary); }
/* 打开后焦点落在标题上只用于定位读屏与 Esc：标题不是可交互元素，不画焦点框 */
.sd-heading h2:focus-visible { outline: none; }
.sd-code {
  color: var(--hs-text-muted);
  font-size: 11px;
  letter-spacing: 0.04em;
  font-variant-numeric: tabular-nums;
}
.sd-meta { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.sd-close { flex: none; }
.sd-body { flex: 1; min-height: 0; overflow: auto; overscroll-behavior: contain; padding: 14px 18px 18px; }
/* 底部操作条最多占六成视口高：面板展开后超出时在操作条内部滚动，正文始终留得出可读高度 */
.sd-foot {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  max-height: 62vh;
  overflow-y: auto;
  overscroll-behavior: contain;
  padding: 12px 18px;
  border-top: 1px solid var(--hs-border-subtle);
  background: var(--hs-bg-surface);
}
@media (max-width: 767px) {
  .sd { width: 100vw; border-left: 0; }
  .sd-head { padding: 12px 14px; }
  .sd-body { padding: 12px 14px 16px; }
  .sd-foot { padding: 12px 14px; }
  .sd-close { min-height: 44px; }
}
</style>
