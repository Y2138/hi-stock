<script setup lang="ts">
import { RadioGroupRoot, RadioGroupItem, RadioGroupIndicator } from 'reka-ui';
defineProps<{ modelValue: string; options: { label: string; value: string }[]; name?: string; disabled?: boolean }>();
const emit = defineEmits<{ 'update:modelValue': [string] }>();
</script>
<template>
  <RadioGroupRoot v-if="options.length > 0" class="ui-radio-group" :model-value="modelValue" :disabled="disabled" :aria-label="name" @update:model-value="(v) => typeof v === 'string' && emit('update:modelValue', v)">
    <RadioGroupItem v-for="option in options" :key="option.value" :value="option.value" class="ui-radio-line">
      <RadioGroupIndicator class="ui-radio-dot" aria-hidden="true" />
      <span>{{ option.label }}</span>
    </RadioGroupItem>
  </RadioGroupRoot>
</template>
<style scoped>
.ui-radio-group { display: grid; gap: 8px; }
.ui-radio-line {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 6px 10px;
  border: 1px solid var(--hs-border-subtle);
  border-radius: var(--hs-radius-inset);
  font-size: 13px;
  color: var(--hs-text-primary);
  cursor: pointer;
  transition: border-color var(--hs-dur-fast) var(--hs-ease-out), background-color var(--hs-dur-fast) var(--hs-ease-out);
}
.ui-radio-line:hover { border-color: var(--hs-border-strong); background: var(--hs-bg-surface-hover); }
.ui-radio-line[data-state='checked'] { border-color: var(--hs-accent-border); background: var(--hs-accent-soft); }
.ui-radio-line:disabled { cursor: not-allowed; opacity: 0.6; }
.ui-radio-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: transparent;
  box-shadow: inset 0 0 0 1px var(--hs-border-strong);
  flex: none;
}
.ui-radio-dot[data-state='checked'] { background: var(--hs-accent); box-shadow: none; }
</style>