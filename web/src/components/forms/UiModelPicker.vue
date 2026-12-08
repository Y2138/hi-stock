<script setup lang="ts">
import { ComboboxRoot, ComboboxAnchor, ComboboxInput, ComboboxTrigger, ComboboxPortal, ComboboxContent, ComboboxViewport, ComboboxItem, ComboboxEmpty } from 'reka-ui';
const model = defineModel<string>({ required: true });
const props = defineProps<{ options: { value: string; label: string }[]; emptyLabel: string }>();
function display(value: unknown) { return props.options.find(o => o.value === value)?.label ?? ''; }
</script>
<template>
  <ComboboxRoot v-model="model"><ComboboxAnchor class="agent-combo">
    <ComboboxInput class="control" aria-label="搜索模型或厂商" placeholder="搜索模型或厂商" :display-value="display"/><ComboboxTrigger type="button" class="btn ghost small">选择</ComboboxTrigger>
  </ComboboxAnchor><ComboboxPortal><ComboboxContent class="agent-combo-pop" position="popper" :side-offset="4"><ComboboxViewport class="agent-combo-view">
    <ComboboxEmpty>没有匹配模型</ComboboxEmpty><ComboboxItem class="agent-combo-item" value="">{{ emptyLabel }}</ComboboxItem>
    <ComboboxItem v-for="o in options" :key="o.value" :value="o.value" class="agent-combo-item">{{ o.label }}</ComboboxItem>
  </ComboboxViewport></ComboboxContent></ComboboxPortal></ComboboxRoot>
</template>
