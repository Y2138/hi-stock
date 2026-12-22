// Local HTTP client only. The running Go service owns credentials, data and checkpoints.
import { setTimeout as wait } from 'node:timers/promises'

async function api(path, body) {
  const response = await fetch('http://127.0.0.1:8899/api/' + path, {
    method: body ? 'POST' : 'GET', redirect: 'error',
    headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
    signal: AbortSignal.timeout(240000),
  })
  if (!response.ok) throw new Error(`${path} HTTP ${response.status}，请检查工作台数据源和任务记录`)
  return response.json()
}

async function main() {
  const [step = 'status', arg, ...extra] = process.argv.slice(2)
  if (extra.length || !['status','catalog','agents','history','reports','daily'].includes(step) ||
      (['status','catalog','agents'].includes(step) && arg) ||
      (['reports','daily'].includes(step) && !/^\d{4}-\d{2}-\d{2}$/.test(arg)) ||
      (step === 'history' && arg !== undefined && !/^([1-9]|[1-9]\d|100)$/.test(arg))) {
    throw new Error('用法：npm run data:init -- [status | catalog | agents | history [批数1-100] | reports YYYY-MM-DD | daily YYYY-MM-DD]')
  }
  const instance = await api('workbench/instance')
  if (instance.service !== 'asset-allocation' || (step !== 'status' && !instance.can_write)) throw new Error('8899 不是可用的本机工作台')
  const state = await api('market/initialization')
  console.log('本机进度', state)
  if (step === 'status') return
  if (step === 'agents') {
    if (!state.catalog_registered) await api('tasks/register', {})
    const main = await api('agents/main')
    if (!main.agent) {
      const created = await api('agents/main/preset', {})
      if (!created.agent) throw new Error('主身份冲突，请在工作台核实后继续')
    }
    const presets = await api('agents/presets')
    let agents = await api('agents')
    if (presets.some(p => !agents.some(a => a.preset_key === p.key))) {
      const result = await api('agents/presets/subagents', {})
      if (result.failed.length) throw new Error('部分预置身份创建失败，请检查 Agent 管理页')
      agents = await api('agents')
    }
    const binding = await api('jobs/workbench_sector_analysis/agents')
    const value = binding.value_independent ? await api('jobs/workbench_value_research/agents') : null
    const rows = presets.map(p => {
      const a = agents.find(a => a.preset_key === p.key)
      const task = value?.eligible_agent_ids?.includes(a?.id) ? value : binding
      return { name: p.name, present: !!a, ready: !!a?.run_ready, bound: !!a && task.agent_ids.includes(a.id) }
    })
    console.table(rows)
    const available = (await api('agents/main')).available
    console.log('主 Agent 可用：', available, '；未调整任务绑定、定时配置或既有研究流程。')
    if (!available || rows.some(x => !x.ready || !x.bound)) console.log('请在工作台核实模型、任务权限及板块和价值研究的参与流派。')
    if (rows.some(x => !x.present)) throw new Error('存在未成功创建的预置身份')
    return
  }
  if (step === 'reports') {
    const result = await api('market/disclosures/sync', { date:arg, reports_only:true })
    console.log(result)
    if (result.status !== 'success') throw new Error('定期报告目录不完整，暂停')
    return
  }
  if (!state.hithink_configured) throw new Error('请先在工作台设置中配置扶摇凭据，不要写入命令或仓库')
  if (step === 'catalog') {
    if (!state.catalog_registered) await api('tasks/register', {})
    if (state.active_stocks && state.calendar_last_open) return console.log('目录与日历已存在，未重复同步；更新请使用工作台任务。')
    const run = await api('jobs/data_market_catalog/trigger', {})
    if (!run.run_id) throw new Error('未收到目录运行号')
    console.log('目录运行号', run.run_id)
    for (let i = 0; i < 120; i++) {
      const r = await api(`data-job-runs/${run.run_id}`)
      if (r.status === 'success') {
        const after = await api('market/initialization'); console.log(after)
        if (!after.active_stocks || !after.calendar_last_open) throw new Error('目录或日历仍为空')
        return
      }
      if (['partial','failed','cancelled','skipped'].includes(r.status)) throw new Error(`目录任务 ${r.status}，请核实运行号`)
      await wait(3000)
    }
    throw new Error('等待超时，不中断服务端任务，请先核对运行号')
  }
  if (!state.active_stocks || !state.calendar_last_open) throw new Error('请先执行 npm run data:init -- catalog')
  const history = step === 'history'
  for (let i = 0; i < (history ? Number(arg ?? 1) : 1); i++) {
    const result = await api('market/disclosures/financial-batch', history ? { mode:'initialize',limit:5 } : {mode:'daily',date:arg,limit:5})
    console.log(result)
    if (!['success','no_pending'].includes(result.status)) throw new Error('有缺口，本轮暂停。按回执核对缺项与 next_after，已入库记录保留。')
    if (!result.has_more) break
    await wait(1000)
  }
  console.log('当前进度', await api('market/initialization'))
}

main().catch(error => { console.error(error.message); process.exitCode = 1 })
