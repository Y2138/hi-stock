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
}>();
const emit = defineEmits<{ close: [] }>();

const titleId = useId();
const dialogEl = ref<HTMLElement | null>(null);
const headingEl = ref<HTMLElement | null>(null);
let previousFocus: HTMLElement | null = null;
let previousOverflow = '';
/** 离场进行中：期间忽略重复的关闭请求，动画不被截断，也不重复通知使用方。 */
const leaving = ref(false);
/** 离场时长，与样式里面板滑出的 200ms 保持一致；transitionend 没来时按它兜底。 */
const LEAVE_MS = 200;
let leaveTimer: ReturnType<typeof setTimeout> | null = null;
let disposed = false;

/**
 * 关闭：先播离场动画，动画结束才通知使用方卸载。
 * 使用方仍以 v-if 控制，所以动画期间组件还在，抽屉里的内容保持完整，不会先变空白再消失。
 */
function requestClose(): void {
  if (leaving.value || disposed) return;
  const panel = dialogEl.value;
  // 读不到面板，或系统要求减少动效（全局规则会把过渡时长压到零）：不做动画，直接关闭
  if (!panel || window.matchMedia('(prefers-reduced-motion: reduce)').matches) {
    emit('close');
    return;
  }
  leaving.value = true;
  const finish = (): void => {
    if (leaveTimer !== null) {
      clearTimeout(leaveTimer);
      leaveTimer = null;
    }
    panel.removeEventListener('transitionend', onEnd);
    if (disposed || !leaving.value) return;
    leaving.value = false;
    emit('close');
  };
  // 只认面板自己的位移结束；按钮等子元素的过渡冒泡上来不算
  const onEnd = (event: TransitionEvent): void => {
    if (event.target === panel && event.propertyName === 'transform') finish();
  };
  panel.addEventListener('transitionend', onEnd);
  leaveTimer = setTimeout(finish, LEAVE_MS + 80);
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
  document.body.style.overflow = previousOverflow;
  if (previousFocus?.isConnected) previousFocus.focus({ preventScroll: true });
}

onMounted(async () => {
  previousFocus = document.activeElement as HTMLElement | null;
  previousOverflow = document.body.style.overflow;
  document.body.style.overflow = 'hidden';
  document.addEventListener('keydown', onDocumentKeydown, true);
  await nextTick();
  headingEl.value?.focus({ preventScroll: true });
});

onBeforeUnmount(() => {
  // 使用方自行卸载（例如路由切换）时离场动画可能还在途中：停掉计时器，不再回传 close
  disposed = true;
  if (leaveTimer !== null) clearTimeout(leaveTimer);
  unlock();
});
</script>

<template>
  <Teleport to="body">
    <Transition name="sd" appear>
      <div
        class="sd-backdrop"
        :class="{ 'is-leaving': leaving }"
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
  transition: background-color 180ms ease;
}
.sd {
  width: min(560px, 92vw);
  height: 100%;
  display: flex;
  flex-direction: column;
  min-width: 0;
  background: var(--hs-bg-surface);
  border-left: 1px solid var(--hs-border-strong);
  box-shadow: var(--hs-shadow);
  transition:
    transform 180ms cubic-bezier(0.2, 0.8, 0.2, 1),
    opacity 180ms ease;
}
/* 离场：抽屉整块向右滑出屏幕（加速离开），遮罩淡出；面板不淡出，避免文字与背景叠影。
   卸载由组件在动画结束后触发。 */
.sd-backdrop.is-leaving { background-color: transparent; }
.sd-backdrop.is-leaving .sd { transform: translateX(100%); transition: transform 200ms cubic-bezier(0.4, 0, 1, 1); }
/* 入场（v-if 挂载时的 appear）：抽屉自右侧 24px 处滑入并淡入，遮罩淡入。
   全局 reduced-motion 规则会把时长压到零，组件据此直接关闭。 */
.sd-enter-from { background-color: transparent; }
.sd-enter-from .sd { transform: translateX(24px); opacity: 0; }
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
