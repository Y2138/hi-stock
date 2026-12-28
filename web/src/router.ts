// 工作台路由：业务页 + 控制面（定时任务 /tasks、实时任务 /realtime-tasks、执行记录 /task-runs、经验管理 /experiences、设置 · Agent /manage）。
// 经验管理已从设置内独立为一级菜单；/memory 保留重定向，旧书签与旧链接照常打开。
import { createRouter, createWebHistory } from "vue-router";
import HomeView from './views/HomeView.vue';
import ExpectationView from "./views/ExpectationView.vue";
import ManagementView from "./views/ManagementView.vue";
import TasksView from "./views/TasksView.vue";
import SectorsView from "./views/SectorsView.vue";
import ValueView from "./views/ValueView.vue";
import PoolView from "./views/PoolView.vue";
import EntryView from "./views/EntryView.vue";
import WatchView from "./views/WatchView.vue";
import MarketNewsView from "./views/MarketNewsView.vue";
import FuturesView from "./views/FuturesView.vue";
import StructureView from "./views/StructureView.vue";
import RealtimeTasksView from "./views/RealtimeTasksView.vue";
import TaskRunsView from "./views/TaskRunsView.vue";
import MemoryView from "./views/MemoryView.vue";
import TopicsView from "./views/TopicsView.vue";

export const router = createRouter({
  history: createWebHistory(),
  scrollBehavior(_to, _from, saved){return saved || {top:0}},
  routes: [
    { path: "/", name:"home", component:HomeView },
    { path: "/research", name: "research", component: () => import('./views/ResearchView.vue') },
    { path: "/expectation", name: "expectation", component: ExpectationView },
    { path: "/sectors", name: "sectors", component: SectorsView },
    { path: "/value", name: "value", component: ValueView },
    { path: "/pool", name: "pool", component: PoolView },
    { path: "/entry", name: "entry", component: EntryView },
    { path: "/watch", name: "watch", component: WatchView },
    { path: "/topics", name: "topics", component: TopicsView },
    { path: "/news", name: "news", component: MarketNewsView },
    { path: "/structure", name: "structure", component: StructureView },
    { path: "/futures", name: "futures", component: FuturesView },
    { path: "/tasks", name: "tasks", component: TasksView },
    { path: "/realtime-tasks", name: "realtime-tasks", component: RealtimeTasksView },
    { path: "/task-runs", name: "task-runs", component: TaskRunsView },
    { path: "/experiences", name: "experiences", component: MemoryView },
    // 旧入口兼容：记忆管理已更名为经验管理
    { path: "/memory", redirect: "/experiences" },
    { path: "/manage", name: "manage", component: ManagementView },
    { path: "/:pathMatch(.*)*", redirect: "/" },
  ],
});
