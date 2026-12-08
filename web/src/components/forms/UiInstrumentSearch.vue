<script setup lang="ts">
import { ref, watch, onBeforeUnmount } from 'vue';
import UiInput from './UiInput.vue';
import { apiClient } from '../../api/client';
export interface InstrumentChoice {code:string;name:string;kind:string}
const props=defineProps<{existing:string[];canWrite:boolean;busy:boolean}>();
const emit=defineEmits<{choose:[InstrumentChoice]}>();
const text=ref(''), rows=ref<InstrumentChoice[]>([]), chosen=ref<InstrumentChoice|null>(null), loading=ref(false), error=ref('');
const kindNames:Record<string,string>={stock:'股票',index:'指数',board:'板块',fund:'基金',etf:'ETF',futures:'期货'};
let request=0, timer:ReturnType<typeof setTimeout>;
function search(){const seq=++request;clearTimeout(timer);rows.value=[];chosen.value=null;error.value='';const q=text.value.trim();loading.value=!!q;if(!q)return;
  timer=setTimeout(async()=>{const r=await apiClient.get<InstrumentChoice[]>(`/api/instruments?q=${encodeURIComponent(q)}&limit=12`);if(seq!==request)return;loading.value=false;if(r.ok)rows.value=r.data;else error.value=r.message},180);
}
watch(text,search,{flush:'sync'});
onBeforeUnmount(()=>{request++;clearTimeout(timer)});
function reset(){text.value=''}
defineExpose({reset});
</script>
<template><section class="picker" aria-label="搜索并添加"><label class="field"><span>搜索并添加</span><UiInput type="search" v-model="text" placeholder="输入标的名称或代码，如 东鹏饮料、605499" :disabled="busy" @keydown.down.prevent="$el.querySelector('.candidate')?.focus()" /></label>
  <p v-if="loading" role="status">正在查询本地标的目录…</p><p v-else-if="error" role="alert">目录读取失败：{{ error }} <button class="btn small" @click="search">重新搜索</button></p>
  <template v-else-if="text.trim()"><p v-if="!rows.length" role="status">目录中没有匹配标的，请更换名称或代码。</p>
    <div v-else class="matches" role="group" aria-label="匹配标的"><button v-for="i in rows" :key="i.code" class="candidate" type="button" :disabled="busy" :aria-pressed="chosen?.code===i.code" @click="chosen=i" @keydown.down.prevent="(($event.currentTarget as HTMLElement).nextElementSibling as HTMLElement|null)?.focus()" @keydown.up.prevent="(($event.currentTarget as HTMLElement).previousElementSibling as HTMLElement|null)?.focus()"><strong>{{ i.name }}</strong><small>{{ i.code }} · {{ kindNames[i.kind] || i.kind }}</small><small v-if="existing.includes(i.code)">已在自选</small></button></div>
    <div v-if="chosen" class="form-actions"><span>已选 {{ chosen.name }} <small>{{ chosen.code }}</small></span><button class="btn primary" :disabled="busy || (!props.canWrite && !existing.includes(chosen.code))" @click="emit('choose',chosen)">{{ existing.includes(chosen.code) ? '打开研究' : '添加到自选' }}</button><small v-if="!canWrite && !existing.includes(chosen.code)">当前不可添加，可浏览已有研究。</small></div>
  </template></section></template>
<style scoped>
.picker { display:grid;gap:8px }
.picker p { margin:0 }
.picker .field { max-width:520px }
.matches { display:flex;flex-wrap:wrap;gap:8px;max-height:180px;overflow:auto }
.candidate { font:inherit;color:inherit;display:flex;align-items:baseline;flex-wrap:wrap;gap:5px 8px;padding:6px 10px;border:1px solid var(--line);border-radius:8px;background:var(--panel);cursor:pointer }
.candidate[aria-pressed=true] { border-color:var(--accent);background:var(--bg) }
.picker small { color:var(--ink-2) }
</style>
