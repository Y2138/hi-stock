// 工作台路由：业务页 + 独立任务中心 /tasks；管理内只留 Agent、全局记忆与设置。
import { createRouter, createWebHistory } from "vue-router";
import HomeView from './views/HomeView.vue';
import ExpectationView from "./views/ExpectationView.vue";
import ManagementView from "./views/ManagementView.vue";
import TasksView from "./views/TasksView.vue";
import SectorsView from "./views/SectorsView.vue";
import PoolView from "./views/PoolView.vue";
import WatchView from "./views/WatchView.vue";
import MarketNewsView from "./views/MarketNewsView.vue";
import FuturesView from "./views/FuturesView.vue";

export const router = createRouter({
  history: createWebHistory(),
  scrollBehavior(_to, _from, saved){return saved || {top:0}},
  routes: [
    { path: "/", name:"home", component:HomeView },
    { path: "/expectation", name: "expectation", component: ExpectationView },
    { path: "/sectors", name: "sectors", component: SectorsView },
    { path: "/pool", name: "pool", component: PoolView },
    { path: "/watch", name: "watch", component: WatchView },
    { path: "/news", name: "news", component: MarketNewsView },
    { path: "/futures", name: "futures", component: FuturesView },
    { path: "/tasks", name: "tasks", component: TasksView },
    { path: "/task-runs", name: "task-runs", component: () => import("./views/TaskRunsView.vue") },
    { path: "/manage", name: "manage", component: ManagementView },
    { path: "/:pathMatch(.*)*", redirect: "/" },
  ],
});
