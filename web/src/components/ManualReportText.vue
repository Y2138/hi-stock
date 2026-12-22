<script setup lang="ts">
import { computed } from 'vue';
const props = defineProps<{ text: string }>();
// Keep the model's output escaped, including strings resembling tags or links.
const lines = computed(() => props.text.split(/\r?\n/).filter(line => line.trim()).map(line => {
  const heading = line.match(/^#{1,6}\s+/);
  const body = heading ? line.slice(heading[0].length) : line.replace(/^[-*]\s+/, '• ');
  return { heading: !!heading, parts: body.split(/(\*\*[^*]+\*\*)/g) };
}));
</script>

<template>
  <div class="hs-body-text report-text">
    <component v-for="(line,i) in lines" :is="line.heading ? 'h4' : 'p'" :key="i"><template v-for="(part,j) in line.parts" :key="j"><strong v-if="j % 2">{{ part.slice(2,-2) }}</strong><template v-else>{{ part }}</template></template></component>
  </div>
</template>

<style scoped>
.report-text { display: grid; gap: 8px; margin-block: 10px; overflow-wrap: anywhere; }
.report-text p, .report-text h4 { margin: 0; white-space: pre-wrap; }
.report-text h4 { margin-top: 6px; font-size: 1.06em; }
</style>
