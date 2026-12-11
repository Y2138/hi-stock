<script setup lang="ts">
// 管理入口：Agent、设置；任务已独立成 /tasks，经验已独立成 /experiences。
import { computed, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import AgentsView from "./AgentsView.vue";
import SettingsView from "./SettingsView.vue";

const route = useRoute();
const router = useRouter();

const TABS = [
  { key: "agents", label: "Agent", component: AgentsView },
  { key: "settings", label: "设置", component: SettingsView },
] as const;

// 设置页的三个分区（模型/行情数据源/消息设置）也带 ?tab=，这里把它们的旧链接归到「设置」，
// 子分区由 SettingsView 自己按同一个参数决定，避免 /manage?tab=messages 落到 Agent。
const SETTINGS_SUBTABS = ["models", "market-data", "messages"];
// 「记忆」已升级为一级菜单「经验管理」：旧 /manage?tab=memory 链接转到新页面。
const requestedTab = typeof route.query.tab === "string" ? route.query.tab : "agents";
if (requestedTab === "memory") void router.replace("/experiences");
const active = ref<string>(
  SETTINGS_SUBTABS.includes(requestedTab) ? "settings" : requestedTab === "memory" ? "agents" : requestedTab,
);
const current = computed(() => TABS.find((tab) => tab.key === active.value) ?? TABS[0]!);

function select(key: string): void {
  active.value = key;
  void router.replace({ path: "/manage", query: { tab: key } });
}
</script>

<template>
  <div class="page">
    <div class="tabs" role="tablist" aria-label="管理分区">
      <button
        v-for="tab in TABS"
        :key="tab.key"
        type="button"
        role="tab"
        class="tab"
        :class="{ active: tab.key === active }"
        :aria-selected="tab.key === active"
        @click="select(tab.key)"
      >{{ tab.label }}</button>
    </div>
    <component :is="current.component" :key="current.key" />
  </div>
</template>

<style scoped>
.tabs { display:flex;gap:6px;margin-bottom:12px;flex-wrap:wrap }
.tab { border:1px solid var(--line, #e6e6e6);background:transparent;border-radius:999px;padding:5px 14px;font-size:13px;color:var(--ink-2, var(--hs-text-secondary));cursor:pointer }
.tab.active { background:var(--panel, var(--hs-bg-surface));color:var(--ink, #222) }
</style>
