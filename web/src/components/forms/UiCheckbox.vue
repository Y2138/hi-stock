<script setup lang="ts">
import { CheckboxRoot, CheckboxIndicator } from 'reka-ui';
defineProps<{ modelValue?: boolean; disabled?: boolean }>();
const emit = defineEmits<{ 'update:modelValue': [boolean] }>();
</script>
<template>
  <CheckboxRoot class="ui-check" :model-value="modelValue === true" :disabled="disabled" @update:model-value="emit('update:modelValue', $event === true)">
    <CheckboxIndicator aria-hidden="true">✓</CheckboxIndicator>
  </CheckboxRoot>
</template>
