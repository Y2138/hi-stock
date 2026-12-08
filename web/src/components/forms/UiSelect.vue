<script setup lang="ts">
import { SelectRoot, SelectTrigger, SelectContent, SelectPortal, SelectViewport, SelectItem, SelectItemText, SelectItemIndicator } from 'reka-ui';
defineOptions({ inheritAttrs: false });
const props = defineProps<{ modelValue: string; options: { label: string; value: string }[]; disabled?: boolean; required?: boolean }>();
const emit = defineEmits<{ 'update:modelValue': [string]; change: [string] }>();
// Prefix each value so the explicit “all” option can represent an empty filter in Reka.
function choose(key: unknown) {
  if (typeof key !== 'string') return;
  const value = key.slice(1);
  emit('update:modelValue', value);
  emit('change', value);
}
</script>
<template>
  <SelectRoot :model-value="options.some(o => o.value === modelValue) ? ':' + modelValue : undefined" :disabled="disabled" :required="required" @update:model-value="choose">
    <SelectTrigger v-bind="$attrs" type="button" class="control ui-trigger">
      <span>{{ props.options.find(o => o.value === modelValue)?.label ?? '请选择' }}</span>
      <svg aria-hidden="true" focusable="false" width="14" height="14" viewBox="0 0 14 14" fill="none" style="flex: none">
        <path d="M3 5 L7 9 L11 5" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" />
      </svg>
    </SelectTrigger>
    <SelectPortal><SelectContent position="popper" :side-offset="4" class="ui-menu">
      <SelectViewport><SelectItem v-for="option in options" :key="option.value" :value="':' + option.value" class="ui-option">
        <SelectItemText>{{ option.label }}</SelectItemText><SelectItemIndicator aria-hidden="true">✓</SelectItemIndicator>
      </SelectItem></SelectViewport>
    </SelectContent></SelectPortal>
  </SelectRoot>
</template>
