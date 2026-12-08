<script setup lang="ts">
const model = defineModel<string | number | null>();
defineProps<{ type?: string; multiline?: boolean }>();
</script>
<template>
  <textarea v-if="multiline" v-model="model" class="control" />
  <input v-else v-model="model" :type="type || 'text'" class="control" />
</template>
