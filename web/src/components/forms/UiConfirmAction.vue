<script setup lang="ts">
import { AlertDialogRoot, AlertDialogTrigger, AlertDialogPortal, AlertDialogOverlay, AlertDialogContent, AlertDialogTitle, AlertDialogDescription, AlertDialogCancel, AlertDialogAction } from 'reka-ui';
defineProps<{ label: string; title: string; description: string; disabled?: boolean }>();
const emit = defineEmits<{ confirm: [] }>();
</script>
<template>
  <AlertDialogRoot><AlertDialogTrigger type="button" class="btn danger" :disabled="disabled">{{ label }}</AlertDialogTrigger>
    <AlertDialogPortal><AlertDialogOverlay class="confirm-overlay"/><AlertDialogContent class="confirm-panel">
      <AlertDialogTitle>{{ title }}</AlertDialogTitle><AlertDialogDescription>{{ description }}</AlertDialogDescription>
      <div class="form-actions"><AlertDialogCancel class="btn" type="button">取消</AlertDialogCancel><AlertDialogAction class="btn danger" type="button" @click="emit('confirm')">确认{{ label }}</AlertDialogAction></div>
    </AlertDialogContent></AlertDialogPortal>
  </AlertDialogRoot>
</template>
<style scoped>
.confirm-overlay { position:fixed;inset:0;z-index:60;background:var(--hs-shadow) }
.confirm-panel { position:fixed;z-index:61;top:50%;left:50%;transform:translate(-50%,-50%);width:min(400px,calc(100% - 24px));border:1px solid var(--line);border-radius:var(--radius);padding:18px;background:var(--panel) }
.confirm-panel h2 { font-size:16px;margin:0 }
.confirm-panel .form-actions { justify-content:flex-end }
</style>
