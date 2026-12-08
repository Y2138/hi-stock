import type pg from 'pg';
import { hithinkGet, HithinkEnvelopeError, HithinkHttpError, type HithinkDeps } from './hithink.js';
import { storeBars } from './service.js';
import { upsertFuturesContract, storeFuturesDailyDetail, storeFuturesRoll } from './commodity-service.js';
import type { Bar } from './types.js';

export const FUTURES_PRODUCTS = ['CU','AL','AU','SC','LH','RB','I','J','MA','TA','UR','PP','LC'] as const;
type Row = Record<string, any>;
const SOURCE = 'hithink_futures';
const items = (data: unknown): Row[] => {
 const value = (data as Row)?.item;
 if (!Array.isArray(value)) throw new Error('期货响应缺少 item 数组');
 return value;
};
const day = (ms: number) => new Date(ms + 8 * 3600000).toISOString().slice(0,10);
export function futuresMonth(row: Row): string | null {
 const match = String(row.thscode).match(/^[A-Z]+(\d{3,4})\./);
 if (!match) return null;
 const token=match[1]!;
 if(token.length===4)return `20${token}`;
 // 郑商所三位年月只依据上市/最后交易日期界定十年，不用系统当前年猜。
 const anchor=String(row.last_trade_date??row.end_date??'');
 if(!/^\d{4}-/.test(anchor))throw new Error('三位月份缺目录日期依据');
 const year=Number(anchor.slice(0,4));
 for(const y of [year-1,year,year+1])if(y%10===Number(token[0]))return `${y}${token.slice(1)}`;
 throw new Error('目录日期与合约月份不一致');
}
export function futuresBars(data: unknown, target: string): Array<Bar & { interest: number | null }> {
 return items(data).filter(r=>r.timestamp!=null&&Number.isFinite(Number(r.timestamp))&&day(Number(r.timestamp))===target).map(r=>{
  const date=day(Number(r.timestamp));
  const [open,high,low,close]=[r.open_price,r.high_price,r.low_price,r.close_price].map(Number);
  if([r.open_price,r.high_price,r.low_price,r.close_price].some(x=>x==null)||![open,high,low,close].every(x=>x!==undefined&&Number.isFinite(x)&&x>0)||high!<Math.max(open!,close!,low!)||low!>Math.min(open!,close!))throw new Error('期货OHLC无效');
  return {date,open:open!,high:high!,low:low!,close:close!,volume:r.volume==null?undefined:Number(r.volume),turnover:r.turnover==null?undefined:Number(r.turnover),adjustment:'none' as const,interest:r.open_interest==null?null:Number(r.open_interest)};
 });
}

/** 只保留稳定错误类别及数值码；不把上游正文、URL或凭据写进缺口。 */
export function futuresFailure(error: unknown, stage: string): Row {
 if(error instanceof HithinkEnvelopeError)return {kind:'upstream_failed',stage,business_code:error.code};
 if(error instanceof HithinkHttpError)return {kind:'upstream_failed',stage,http_status:error.status};
 const sqlCode=(error as {code?:unknown})?.code;
 if(typeof sqlCode==='string'&&/^[0-9A-Z]{5}$/.test(sqlCode))return {kind:'storage_failed',stage,sql_state:sqlCode};
 return {kind:stage==='parse'?'invalid':stage==='fetch'?'upstream_failed':'storage_failed',stage};
}

/**
 * 剔除名单：上游目录仍挂着、但日线始终取不到的合约不再反复请求。
 * 只读这张表决定"拉不拉"，不改上游目录，也不动已存历史。
 */
export async function loadFuturesExclusions(pool: Pick<pg.Pool, 'query'>): Promise<Set<string>> {
 const rows = await pool.query<{ code: string }>('SELECT code FROM market_futures_contract_exclusion');
 return new Set(rows.rows.map((row) => String(row.code).trim().toUpperCase()));
}

/** 登记剔除：重复登记只更新原因，保留第一次登记时间。 */
export async function excludeFuturesContracts(
 pool: Pick<pg.Pool, 'query'>,
 input: { codes: string[]; reason: string; createdBy?: string },
): Promise<{ added: number }> {
 const reason = input.reason.trim();
 if (!reason) throw new Error('剔除必须写明原因');
 const codes = [...new Set(input.codes.map((code) => code.trim().toUpperCase()).filter(Boolean))];
 if (codes.length === 0) return { added: 0 };
 const rows = await pool.query<{ code: string }>(
  `INSERT INTO market_futures_contract_exclusion (code, exchange, product_code, reason, created_by)
   VALUES ${codes.map((_, index) => `($${index * 3 + 1}, $${index * 3 + 2}, $${index * 3 + 3}, $${codes.length * 3 + 1}, $${codes.length * 3 + 2})`).join(', ')}
   ON CONFLICT (code) DO UPDATE SET reason = EXCLUDED.reason, created_by = EXCLUDED.created_by
   RETURNING code`,
  [...codes.flatMap((code) => {
   const exchange = code.includes('.') ? code.split('.').at(-1)! : null;
   const product = code.match(/^[A-Z]+/u)?.[0] ?? null;
   return [code, exchange, product];
  }), reason, input.createdBy ?? 'operator'],
 );
 return { added: rows.rows.length };
}

/** 纯函数：按剔除名单过滤上游活动合约，返回保留项与被剔除数量。 */
export function filterExcludedContracts<T>(
 contracts: T[],
 excluded: Set<string>,
 codeOf: (row: T) => string,
): { kept: T[]; excludedCount: number } {
 const kept = contracts.filter((row) => !excluded.has(codeOf(row).trim().toUpperCase()));
 return { kept, excludedCount: contracts.length - kept.length };
}

/** 公开数据串行获取，密钥仅由 hithinkGet 从设置表读取。 */
export async function syncFuturesDaily(pool: pg.Pool,target: string,deps: HithinkDeps = {}) {
 if(!/^\d{4}-\d{2}-\d{2}$/.test(target))throw new Error('目标日格式无效');
 const targetStart=Date.parse(`${target}T00:00:00+08:00`);
 if(!Number.isFinite(targetStart)||day(targetStart)!==target)throw new Error('目标日无效');
 const historical = target < day(Date.now());
 // 单日接口实测会假空：固定前七日缓冲，只解析/存储目标日，不滚动取最近100根。
 const get=async(endpoint:string,params:Record<string,string|number>={})=>{
  const request=endpoint==='/api/futures/prices/daily'
   ? {...params,start:params.start??targetStart-7*86400000,end:targetStart+86400000-1}:params;
  for(let attempt=0;;attempt++){
   try{return await hithinkGet(endpoint,request,{...deps,db:pool});}
   catch(error){
    // hithinkGet已负责429/4001；这里仅补瞬时5003及服务端5xx的两次有界退避。
    const transient=(error instanceof HithinkEnvelopeError&&error.code===5003)||(error instanceof HithinkHttpError&&error.status>=500);
    if(!transient||attempt>=2)throw error;
    await (deps.sleep??((ms:number)=>new Promise<void>(resolve=>setTimeout(resolve,ms))))(1000*2**attempt);
   }
  }
 };
 const loadTargetBars=async(code:string,onStage:(stage:string)=>void)=>{
  for(let attempt=0;attempt<3;attempt++){
   onStage('fetch');
   const data=await get('/api/futures/prices/daily',{thscode:code,...(attempt>0?{start:targetStart-(7+attempt)*86400000}:{})});
   onStage('parse');
   const bars=futuresBars(data,target);
   if(bars.length||attempt===2)return bars;
   await (deps.sleep??((ms:number)=>new Promise<void>(resolve=>setTimeout(resolve,ms))))(1000*2**attempt);
  }
  return [];
 };
 // 剔除名单在本次运行开头读一次：名单变化下一轮生效，不会中途改变已开始的同步
 const exclusions = await loadFuturesExclusions(pool);
 const catalog:Row[]=[];
 for(let offset=0;offset<20000;offset+=1000){const page=items(await get('/api/futures/contracts/list',{limit:1000,offset}));catalog.push(...page);if(page.length<1000)break;if(offset===19000)throw new Error('合约分页超出安全上限');}
 const varieties=items(await get('/api/futures/varieties/list'));
 const mains=historical ? [] : items(await get('/api/futures/contracts/main-list'));
 const continuous=items(await get('/api/futures/contracts/main-continuous-list'));
 const historicalMain = historical ? (await pool.query<{ continuous_code: string; contract_code: string }>(
   `SELECT c.code AS continuous_code, u.code AS contract_code FROM market_futures_roll r
      JOIN market_instrument c ON c.id = r.continuous_instrument_id
      JOIN market_instrument u ON u.id = r.underlying_instrument_id
     WHERE r.trade_date = $1::date AND r.source = $2 AND r.method_code = 'source_defined_current'`,
   [target, SOURCE],
 )).rows : [];
 const mainByContinuous = new Map(historicalMain.map((row) => [row.continuous_code, row.contract_code]));
 const report:Row[]=[];
 const coverage=async(product:string,dataset:string,status:string,expected:number|null,written:number,latest:string|null,gaps:unknown[])=>{
 await pool.query(`INSERT INTO futures_sync_coverage(product_code,target_date,dataset,status,expected_count,written_count,latest_date,source,gaps)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb) ON CONFLICT(product_code,target_date,dataset) DO UPDATE SET status=EXCLUDED.status,expected_count=EXCLUDED.expected_count,written_count=EXCLUDED.written_count,latest_date=EXCLUDED.latest_date,gaps=EXCLUDED.gaps,updated_at=now()`,[product,target,dataset,status,expected,written,latest,SOURCE,JSON.stringify(gaps)]);
 };
 for(const product of FUTURES_PRODUCTS){
 const gaps:Row[]=[];
 const variety=varieties.find(r=>String(r.variety_code).toUpperCase()===product);
 const activeAll=catalog.filter(r=>String(r.variety_code).toUpperCase()===product&&/^[A-Z]+\d{3,4}\./.test(r.thscode)&&!/(?:8888|7777|9999|00)\./.test(r.thscode)&&(!r.list_date||r.list_date<=target)&&(!r.end_date||r.end_date>=target)&&(!r.last_trade_date||r.last_trade_date>=target));
 // 剔除名单里的合约不再请求，也不进缺口：它们已经按配置放弃，不该每天再报一次
 const filtered = filterExcludedContracts(activeAll, exclusions, (row) => String(row.thscode ?? ''));
 const active = filtered.kept;
 const cont=continuous.find(r=>new RegExp(`^${product}ZL\\.`).test(r.thscode));
 const main=mains.find(r=>new RegExp(`^${product}\\d`).test(r.thscode));
 const receiptContract = historical ? mainByContinuous.get(cont?.thscode) : main?.thscode;
 let written=0,latest:string|null=null,mainLatest:string|null=null;
 const saveContract=async(r:Row,kind:'listed'|'main_continuous',code:string)=>{
 if (historical) {
   const existing = await pool.query<{ id: string }>(
     "SELECT id::text FROM market_instrument WHERE code = $1 AND kind = 'futures'", [code],
   );
   if (existing.rows[0]) return existing.rows[0].id;
 }
 const id=await upsertFuturesContract(pool,{code,name:r.name,exchange:r.exchange_code??variety?.exchange_code??'UNKNOWN',commodityCode:product,contractKind:kind,contractMonth:kind==='listed'?futuresMonth(r):null,multiplier:variety?.contract_multiplier??null,priceUnit:variety?.price_unit??null,lastTradeDate:r.last_trade_date??null,source:SOURCE});
 await pool.query(`UPDATE market_futures_contract SET tick_size=$2,listed_date=$3,end_date=$4,external_code=$5,trade_unit=$6,source_as_of=NULL WHERE instrument_id=$1`,[id,variety?.tick_size??null,r.list_date??null,r.end_date??null,r.thscode,variety?.trade_unit??null]);
 return id;
 };
 for(const r of active){
 let stage='catalog';
 try{
 const id=await saveContract(r,'listed',r.thscode);
 const bars=await loadTargetBars(r.thscode,value=>{stage=value;});
 if(!bars.length){gaps.push({code:r.thscode,kind:'missing',stage:'fetch',attempts:3,reason:'三次请求仍无目标日日线，上游返回空或仅邻近日数据'});continue;}
 stage='store_bars';
 await storeBars(pool,id,'futures_day',bars,SOURCE,{markIndicator:false,insertOnly:historical});
 stage='store_detail';
 for(const bar of bars)await storeFuturesDailyDetail(pool,{code:r.thscode,tradeDate:bar.date,openInterest:bar.interest,source:SOURCE,rawSummary:{settlement_status:'missing',reason:'日K接口不提供结算价'}},{insertOnly:historical});
 latest=target;written++;
 }catch(error){gaps.push({code:r.thscode,...futuresFailure(error,stage)});}
 }
 await coverage(product,'daily',active.length>0&&written===active.length?'ok':written?'partial':'missing',active.length,written,latest,gaps);
 if(!variety)gaps.push({kind:'metadata_missing'});
 await coverage(product,'catalog',active.length&&variety?'ok':'missing',active.length,active.length,null,variety?[]:['品种资料缺失']);
 let continuousStage='catalog';
 try{
 if(!cont){gaps.push({kind:'missing',stage:'continuous_catalog'});await coverage(product,'continuous','missing',1,0,null,['主连清单缺失']);}
 else {
 // 使用来源完整代码独立存储，绝不覆盖既有 CU0/LC0 的其他供应商历史。
 const id=await saveContract(cont,'main_continuous',cont.thscode);
 const bars=await loadTargetBars(cont.thscode,value=>{continuousStage=value;});
 continuousStage='store_bars';await storeBars(pool,id,'futures_day',bars,SOURCE,{markIndicator:false,insertOnly:historical});
 mainLatest=bars.at(-1)?.date??null;
 continuousStage='store_mapping';
 // 当前主力清单不能反填历史日期的成分。
 if(target===day(Date.now())&&main&&active.some(r=>r.thscode===main.thscode)&&mainLatest===target)await storeFuturesRoll(pool,{continuousCode:cont.thscode,underlyingCode:main.thscode,tradeDate:target,methodCode:'source_defined_current',source:SOURCE,rollReason:'供应商当前主力清单；算法未披露；不回填历史映射'});
 if(!bars.length)gaps.push({code:cont.thscode,kind:'missing',stage:'continuous_fetch',attempts:3,reason:'三次请求仍无目标日主连日线'});
 await coverage(product,'continuous',bars.length?'ok':'missing',1,bars.length?1:0,mainLatest,['供应商换月算法未披露；历史成分映射未覆盖']);
 }
 }catch(error){const gap={code:cont?.thscode,...futuresFailure(error,continuousStage)};gaps.push(gap);await coverage(product,'continuous','upstream_failed',1,0,null,[gap]);}
 // 仓单原值及单位缺口逐条保存，不把仓单冒充库存，不猜吨/张换算。
 try{
   const stored = historical ? Number((await pool.query<{ n: string }>(
     `SELECT count(*)::text AS n FROM futures_receipt_observation
        WHERE product_code = $1 AND report_date = $2::date AND source = $3
          AND ($4::text IS NULL OR external_code = $4)`,
     [product, target, SOURCE, receiptContract ?? null],
   )).rows[0]?.n ?? 0) : 0;
   if (stored > 0) {
     await coverage(product, 'warehouse_warrant', 'ok', null, stored, target, ['复用库内目标日仓单']);
   } else if (!receiptContract) {
     const reason = '目标日缺可核主力合约映射，仓单待补';
     if (historical) gaps.push({ stage: 'warehouse_warrant', kind: 'missing', reason });
     await coverage(product, 'warehouse_warrant', 'missing', null, 0, null, [reason]);
   } else {
     const receipts = items(await get('/api/futures/warehouse-receipts/historical', {
       thscode: receiptContract, start_date: target, end_date: target,
     })).filter((row) => row.date === target);
     for (const row of receipts) {
       if (row.amount == null || !Number.isFinite(Number(row.amount))) throw new Error('仓单值无效');
       await pool.query(
         `INSERT INTO futures_receipt_observation(product_code,report_date,external_code,amount,amount_change,equivalent_lots,source)
          VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(product_code,report_date,external_code,source)
          ${historical ? 'DO NOTHING' : 'DO UPDATE SET amount=EXCLUDED.amount,amount_change=EXCLUDED.amount_change,equivalent_lots=EXCLUDED.equivalent_lots,fetched_at=now()'}`,
         [product, target, receiptContract, row.amount, row.amount_change, row.equivalent_lots, SOURCE],
       );
     }
     const reason = receipts.length ? '原始数量单位未披露，不作换算' : '上游没有返回目标日仓单';
     if (historical && !receipts.length) gaps.push({ stage: 'warehouse_warrant', kind: 'missing', reason });
     await coverage(product, 'warehouse_warrant', receipts.length ? 'ok' : 'missing', null, receipts.length, receipts.length ? target : null, [reason]);
   }
 } catch {
   const reason = '仓单获取失败';
   if (historical) gaps.push({ stage: 'warehouse_warrant', kind: 'upstream_failed', reason });
   await coverage(product, 'warehouse_warrant', 'upstream_failed', null, 0, null, [reason]);
 }
 await coverage(product,'settlement','unsupported',active.length,0,null,['日K接口不提供结算价；未用收盘替代']);
 await coverage(product,'inventory','unsupported',null,0,null,['本接口无总库存；原铜官方周库存由独立任务保留']);
 report.push({product,expected:active.length,written,latest,continuous_latest:mainLatest,excluded:filtered.excludedCount,gaps});
 }
 return {target,products:report,status:report.every(r=>r.expected>0&&r.expected===r.written&&r.continuous_latest===target&&(!historical||r.gaps.length===0))?'success':report.every(r=>r.written===0&&r.continuous_latest!==target)?'failed':'partial'};
}
