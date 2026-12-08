<script setup lang="ts">
// 全局弹窗宿主：挂在应用壳上，业务页面通过 openMarketDrawer 打开同一个抽屉。
// MarketDrawer 自身不带 v-if，宿主按 open 决定挂载，关闭后彻底卸载。
import MarketDrawer from "./MarketDrawer.vue";
import { closeMarketDrawer, marketDrawer } from "../utils/market-drawer";
</script>

<template>
  <MarketDrawer
    v-if="marketDrawer.open"
    :open="true"
    :target="marketDrawer.target"
    @close="closeMarketDrawer"
  />
</template>
