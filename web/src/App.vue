<script setup lang="ts">
// 工作台外壳：hi-stock 2.0 交易席驾驶舱骨架（DESIGN.md · 方向 C）。
// 左侧 206px 模块化导航 + 顶部状态条 + 流式业务主区；明暗双主题只切 data-theme，不重建组件。
import { computed, nextTick, onMounted, ref, watch } from "vue";
import { RouterView, useRoute } from "vue-router";
import MarketDrawerHost from "./components/MarketDrawerHost.vue";
import TaskRunDrawerHost from "./components/TaskRunDrawerHost.vue";

type Theme = "dark" | "light";

const route = useRoute();
const menuOpen = ref(false);
const theme = ref<Theme>("light");
const today = ref(shanghaiToday());

/** 侧栏三段分组：工作区 / 市场数据 / 控制面。未接入的模块按设计保留为规划态。 */
const groups = [
  {
    title: "工作区",
    items: [
      { to: "/", label: "首页驾驶舱" },
      { to: "/expectation", label: "大盘结论" },
      { to: "/sectors", label: "板块分析" },
      { to: "/pool", label: "关注池" },
      { to: "/watch", label: "自选研究" },
      { to: "/topics", label: "主题研究" },
    ],
  },
  {
    title: "市场数据",
    items: [
      { to: "/structure", label: "市场结构" },
      { to: "/futures", label: "期货" },
      { to: "/news", label: "市场消息" },
    ],
  },
  {
    title: "控制面",
    items: [
      { to: "/tasks", label: "定时任务" },
      { to: "/realtime-tasks", label: "实时任务" },
      { to: "/task-runs", label: "执行记录" },
      { to: "/experiences", label: "经验管理" },
      { to: "/manage", label: "设置 · Agent" },
    ],
  },
] as const;

function shanghaiToday(): string {
  return new Intl.DateTimeFormat("sv-SE", { timeZone: "Asia/Shanghai" }).format(new Date());
}

function weekdayOf(date: string): string {
  const at = new Date(`${date}T12:00:00+08:00`);
  return Number.isFinite(at.getTime())
    ? new Intl.DateTimeFormat("zh-CN", { timeZone: "Asia/Shanghai", weekday: "short" }).format(at)
    : "";
}

/** 交易状态只按本机时钟给出粗粒度提示，不替代交易日历与行情时点。 */
const sessionLabel = computed(() => {
  const parts = new Intl.DateTimeFormat("en-GB", {
    timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", hourCycle: "h23",
  }).formatToParts(new Date());
  const pick = (type: string) => Number(parts.find((part) => part.type === type)?.value ?? 0);
  const minutes = pick("hour") * 60 + pick("minute");
  if (minutes >= 9 * 60 + 30 && minutes <= 11 * 60 + 30) return "交易中";
  if (minutes >= 13 * 60 && minutes <= 15 * 60) return "交易中";
  return "已收盘";
});

function applyTheme(next: Theme): void {
  theme.value = next;
  document.documentElement.dataset.theme = next;
  try {
    localStorage.setItem("hs_theme", next);
  } catch {
    // 隐私模式下写不了本地存储：本次会话内仍然生效
  }
}

onMounted(() => {
  const saved = (() => {
    try {
      return localStorage.getItem("hs_theme");
    } catch {
      return null;
    }
  })();
  applyTheme(saved === "dark" || saved === "light"
    ? saved
    : window.matchMedia?.("(prefers-color-scheme: dark)").matches ? "dark" : "light");
  today.value = shanghaiToday();
  void nextTick(() => document.querySelector<HTMLElement>("a.side-link.router-link-active")?.scrollIntoView({ block: "nearest" }));
});

watch(() => route.path, () => {
  menuOpen.value = false;
  today.value = shanghaiToday();
});
</script>

<template>
  <MarketDrawerHost />
  <!-- 全局执行详情抽屉：任何页面的运行号入口都打开同一个抽屉（叠层 z-index 55） -->
  <TaskRunDrawerHost />
  <div class="shell">
    <aside class="sidebar" :class="{ open: menuOpen }" :aria-label="'工作台侧栏导航'">
      <div class="side-brand">
        <span class="side-brand-mark" aria-hidden="true"></span>
        <span>hi-stock <small>2.0</small></span>
      </div>
      <nav class="side-nav">
        <div v-for="group in groups" :key="group.title" class="side-group">
          <p class="side-group-title">{{ group.title }}</p>
          <template v-for="item in group.items" :key="item.label">
            <router-link :to="item.to" class="side-link">
              <span>{{ item.label }}</span>
            </router-link>
          </template>
        </div>
      </nav>
      <div class="side-foot">
        <div class="theme-switch" role="group" aria-label="明暗主题">
          <button type="button" :aria-pressed="theme === 'dark'" @click="applyTheme('dark')">暗色</button>
          <button type="button" :aria-pressed="theme === 'light'" @click="applyTheme('light')">浅色</button>
        </div>
        <p class="side-footnote num">{{ today }} · {{ sessionLabel }}（按本机时钟）</p>
      </div>
    </aside>

    <!-- 移动端抽屉遮罩：随侧栏 240ms 同步淡入淡出（DESIGN.md §6.3） -->
    <Transition name="hs-fade">
      <div v-if="menuOpen" class="sidebar-overlay" @click="menuOpen = false"></div>
    </Transition>

    <div class="main">
      <header class="statusbar">
        <div class="statusbar-left">
          <button type="button" class="hamburger" aria-label="打开导航" :aria-expanded="menuOpen" @click="menuOpen = !menuOpen">
            <span aria-hidden="true"></span><span aria-hidden="true"></span><span aria-hidden="true"></span>
          </button>
          <span class="status-dot" aria-hidden="true"></span>
          <span class="num">{{ today }} {{ weekdayOf(today) }}</span>
          <span class="status-sep" aria-hidden="true">·</span>
          <span>{{ sessionLabel }}</span>
          <span class="status-hint">行情时点以各结论标注为准</span>
        </div>
        <div class="statusbar-right">
          <button type="button" class="theme-icon" :aria-label="theme === 'dark' ? '切换到浅色' : '切换到暗色'"
            @click="applyTheme(theme === 'dark' ? 'light' : 'dark')">
            {{ theme === "dark" ? "浅色" : "暗色" }}
          </button>
        </div>
      </header>
      <main class="content">
        <!-- 路由切换：用纯 CSS 淡入替代 Transition mode="out-in"，避免频繁切换菜单时触发 Vue 3 out-in 过渡卡死白屏 -->
        <RouterView v-slot="{ Component, route: currentRoute }">
          <div v-if="Component" :key="currentRoute.path" class="route-stage">
            <component :is="Component" />
          </div>
        </RouterView>
      </main>
    </div>
  </div>
</template>
