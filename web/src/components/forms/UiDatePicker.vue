<script setup lang="ts">
import { ref } from 'vue';
import { parseDate, type DateValue } from '@internationalized/date';
import { PopoverRoot, PopoverTrigger, PopoverPortal, PopoverContent, CalendarRoot, CalendarPrev, CalendarNext, CalendarHeading, CalendarGrid, CalendarGridHead, CalendarGridBody, CalendarGridRow, CalendarHeadCell, CalendarCell, CalendarCellTrigger } from 'reka-ui';
defineOptions({ inheritAttrs: false });
const model = defineModel<string>({ required: true });
defineProps<{ max?: string; disabled?: boolean }>();
const open = ref(false);
function choose(day?: DateValue) {
  if (!day) return;
  model.value = day.toString();
  open.value = false;
}
</script>
<template>
  <PopoverRoot v-model:open="open"><PopoverTrigger v-bind="$attrs" type="button" class="control ui-trigger" :disabled="disabled">
    <span>{{ model || '选择日期' }}</span><span aria-hidden="true">▦</span>
  </PopoverTrigger>
  <PopoverPortal><PopoverContent class="ui-calendar" align="start" :side-offset="4" aria-label="选择日期">
    <CalendarRoot v-slot="{grid, weekDays}" locale="zh-CN" :week-starts-on="1" :model-value="model ? parseDate(model) : null" :max-value="max ? parseDate(max) : undefined" :default-placeholder="!model && max ? parseDate(max) : undefined" prevent-deselect initial-focus @update:model-value="choose">
      <div class="ui-month"><CalendarPrev aria-label="上个月">‹</CalendarPrev><CalendarHeading/><CalendarNext aria-label="下个月">›</CalendarNext></div>
      <CalendarGrid v-for="month in grid" :key="month.value.toString()"><CalendarGridHead><CalendarGridRow><CalendarHeadCell v-for="day in weekDays" :key="day">{{ day }}</CalendarHeadCell></CalendarGridRow></CalendarGridHead>
        <CalendarGridBody><CalendarGridRow v-for="week in month.rows" :key="week[0]?.toString()"><CalendarCell v-for="day in week" :key="day.toString()" :date="day"><CalendarCellTrigger :day="day" :month="month.value"/></CalendarCell></CalendarGridRow></CalendarGridBody>
      </CalendarGrid>
    </CalendarRoot>
  </PopoverContent></PopoverPortal></PopoverRoot>
</template>
