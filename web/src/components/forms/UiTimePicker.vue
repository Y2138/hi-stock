<script setup lang="ts">
import UiSelect from './UiSelect.vue';
const model = defineModel<string>({ required: true });
function options(count: number) {
  return Array.from({length: count}, (_, i) => { const value = String(i).padStart(2, '0'); return {label: value, value}; });
}
const hours = options(24), minutes = options(60);
</script>
<template><span role="group" class="ui-time">
  <UiSelect aria-label="小时" :options="hours" :model-value="model.slice(0,2)" @update:model-value="model = $event + model.slice(2)" />
  <span aria-hidden="true">:</span>
  <UiSelect aria-label="分钟" :options="minutes" :model-value="model.slice(3)" @update:model-value="model = model.slice(0,3) + $event" />
</span></template>
