// SECTOR_PG_TEST=1 npx vitest run server/modules/workbench/submission-service.pg.test.ts
// 仅使用本机已缓存镜像；一次性空库在 tmpfs 中，不接受连接串，不挂载业务卷。
import { execFileSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { afterAll, beforeAll, describe, expect, it, vi } from 'vitest';
import { sectorSubmitTool } from './agent-tool-loop.js';
import { workbenchRoutes } from './routes.js';
import { readSectorStagedSelection, selectionFromStaged } from './submission-service.js';

const docker = (...args: string[]) => execFileSync('docker', args, {encoding:'utf8'}).trim();
describe.skipIf(process.env.SECTOR_PG_TEST !== '1')('分批提交：实际 PostgreSQL 事务与入口', () => {
  let container: string, db: pg.Pool;
  const key = { run_id:'1', branch_id:'agent:1' };
  const ref = 'sector:B:2026-12-01';
  const board = {board_code:'B',reason:'选中',evidence_refs:[ref]};
  const pick = (code: string) => ({code, board_code:'B',reason:'理由',evidence_refs:[ref],
    indicators:[{name:'覆盖',value:'100',unit:'%',observed_at:'2026-12-01',evidence_ref:ref}],
    entry:{target_date:'2026-12-02',status:'待触发',condition:'突破',invalidation:'跌破'}});
  const post = async (body: Record<string,unknown>) => (await workbenchRoutes.submitSectorSelection({pool:db,body:{...key,...body}} as never)).data;
  const state = (branchId='agent:1') => readSectorStagedSelection(db,{runId:'1',branchId});
  beforeAll(async () => {
    vi.stubEnv('WORKBENCH_MODE','isolated');
    const password = randomUUID();
    container = docker('run','--rm','--pull=never','-d','--tmpfs','/var/lib/postgresql/data','-e',`POSTGRES_PASSWORD=${password}`,'-p','127.0.0.1::5432','postgres:16-alpine');
    const port = Number(docker('port',container,'5432/tcp').split(':').pop());
    db = new pg.Pool({host:'127.0.0.1',port,user:'postgres',password,database:'postgres'});
    await vi.waitFor(async () => { await db.query('SELECT 1'); },{timeout:20000,interval:200});
    await db.query(`CREATE TABLE job_definition(id bigint primary key,code text);
      CREATE TABLE job_run(id bigint primary key, job_id bigint, target_date date, run_snapshot jsonb, artifacts jsonb,
        attempt_count integer NOT NULL DEFAULT 0, status text NOT NULL DEFAULT 'running', pipeline_protocol text);
      CREATE TABLE agent_version(id bigint, prompt_revision_id bigint, model_id bigint, model_snapshot jsonb, tools jsonb);
      CREATE TABLE job_prompt(id bigint, code text);
      CREATE TABLE job_prompt_revision(id bigint,content text);
      CREATE TABLE agent_tool_audit(tool_name text,args jsonb,result_sha256 text,status text);
      CREATE TABLE market_instrument(id bigint,code text); CREATE TABLE market_board(instrument_id bigint,active boolean);
      INSERT INTO market_instrument VALUES(1,'B'); INSERT INTO market_board VALUES(1,true);
      INSERT INTO job_definition VALUES(1,'workbench_sector_analysis');
      INSERT INTO agent_version SELECT n,null,null,null,'["submit_sector_selection"]'::jsonb FROM generate_series(1,3) n;`);
    for (const file of ['0214_task_submission.sql','0229_sector_submission_stages.sql']) await db.query(readFileSync(`server/migrations/${file}`,'utf8'));
    const snap = {schema:'run_snapshot.v1', agents:['1','2','3'].map(id => ({branch_id:`agent:${id}`,agent_id:id,agent_version_id:id,tools:['submit_sector_selection']})),facts:{for_date:'2026-12-02',board_members:{B:['A','B','C']}}};
    await db.query("INSERT INTO job_run VALUES(1,1,'2026-12-01',$1),(2,1,'2026-12-01',$2)",[JSON.stringify({...snap,sector_submission_protocol:'staged.v1'}),JSON.stringify(snap)]);
    await db.query('UPDATE job_run SET artifacts=$1 WHERE id=1',[JSON.stringify([{kind:'sector_evidence',run_id:'1',branches:Object.fromEntries(['1','2','3'].map(id=>[id,{entries:{S1:{ref}}}]))}])]);
  },30000);
  afterAll(async () => { vi.unstubAllEnvs(); await db?.end(); if (container) docker('stop','-t','1',container); });
  it('旧运行一次性仍有效；新运行不能跳过阶段，工具强制绑定分支', async () => {
    expect((await post({run_id:'2',boards:[],candidates:[]})).stage).toBe('sector_selection');
    await expect(post({boards:[],candidates:[]})).rejects.toMatchObject({code:'SECTOR_PROTOCOL_MISMATCH'});
    await expect(post({stage:'complete',empty_reason:'无'})).rejects.toMatchObject({code:'BOARDS_NOT_SUBMITTED'});
    const tool=sectorSubmitTool().handler(db,{...key,stage:'sector'});
    await tool({stage:'boards',boards:[board],branch_id:'agent:2'});
    expect((await state('agent:2')).boards).toBeNull();
    await expect(post({stage:'boards',branch_id:'agent:2',boards:[{...board,evidence_refs:['outside-ledger']}]})).rejects.toMatchObject({code:'EVIDENCE_NOT_PROVIDED'});
  });
  it('并发候选不丢；同批重取原回执不写审计；完成后拒绝一切变更', async () => {
    const batch=(code:string) => post({stage:'candidates',candidates:[pick(code)]});
    await expect(post({stage:'candidates',candidates:Array(4).fill(pick('A'))})).rejects.toMatchObject({code:'SECTOR_STAGE_PAYLOAD'});
    const [first] = await Promise.all([batch('A'),batch('B')]);
    await expect(batch('D')).rejects.toMatchObject({code:'BOARD_MEMBERSHIP_MISMATCH'});
    await expect(post({stage:'boards',boards:[]})).rejects.toMatchObject({code:'SUBMISSION_CONFLICT'});
    const done=await post({stage:'complete'});
    const count=async()=> (await db.query('SELECT count(*) FROM agent_tool_audit')).rows[0].count;
    const before=await count();
    expect(await batch('A')).toMatchObject({submission_id:first.submission_id,reused:true});
    expect(await post({stage:'complete'})).toMatchObject({submission_id:done.submission_id,reused:true});
    await expect(batch('C')).rejects.toMatchObject({code:'BRANCH_COMPLETED'});
    expect(await count()).toBe(before);
    expect((await state()).candidates.map(x=>x.code).sort()).toEqual(['A','B']);
  });
  it('候选与完成抢锁：完成回执数量和不可变的最终候选一致', async () => {
    const send=(args:Record<string,unknown>) => post({...args,branch_id:'agent:3'});
    await send({stage:'boards',boards:[board]});
    await send({stage:'candidates',candidates:[pick('A')]});
    const [done, late] = await Promise.allSettled([send({stage:'complete'}),send({stage:'candidates',candidates:[pick('B')]})]);
    expect(done.status).toBe('fulfilled');
    if (done.status !== 'fulfilled') throw done.reason;
    const final=await state('agent:3');
    expect(final.completed).toBe(true);
    expect(done.value.candidates_count).toBe(final.candidates.length);
    expect(final.candidates.length).toBe(late.status === 'fulfilled' ? 2 : 1);
    if (late.status === 'rejected') expect(late.reason.code).toBe('BRANCH_COMPLETED');
  });
  it('另一个分支空候选必须带原因；审计失败时回执也回滚', async () => {
    const send=(args:Record<string,unknown>) => post({...args,branch_id:'agent:2'});
    await send({stage:'boards',boards:[board]});
    await expect(send({stage:'complete'})).rejects.toMatchObject({code:'EMPTY_REASON_INVALID'});
    const reason='成分走势均未满足触发条件';
    await db.query("ALTER TABLE agent_tool_audit ADD CHECK(tool_name!='submit_sector_complete') NOT VALID");
    await expect(send({stage:'complete',empty_reason:reason})).rejects.toMatchObject({code:'AUDIT_WRITE_FAILED'});
    expect((await state('agent:2')).completed).toBe(false);
    await db.query('ALTER TABLE agent_tool_audit DROP CONSTRAINT agent_tool_audit_tool_name_check');
    await send({stage:'complete',empty_reason:reason});
    expect(selectionFromStaged(await state('agent:2'))).toMatchObject({ok:true,selection:{empty_reason:reason,candidates:[]}});
  });
});
