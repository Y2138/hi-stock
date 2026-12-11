<script setup lang="ts">
// 全局执行详情抽屉宿主：挂在应用壳上（紧邻 MarketDrawerHost），
// 业务页面只调 openTaskRunDrawer，所有运行号入口共用同一个抽屉。
// TaskRunDrawer 自身不带 v-if，宿主按 open 决定挂载，关闭后彻底卸载、迟到回包随之丢弃。
import TaskRunDrawer from "./TaskRunDrawer.vue";
import { closeTaskRunDrawer, taskRunDrawer } from "../utils/task-run-drawer";
</script>

<template>
  <TaskRunDrawer
    v-if="taskRunDrawer.open && taskRunDrawer.target"
    :target="taskRunDrawer.target"
    @close="closeTaskRunDrawer"
  />
</template>