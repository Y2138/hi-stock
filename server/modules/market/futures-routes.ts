import type pg from 'pg';
import { apiErrors } from '../../http/router.js';
import { readFuturesTab } from './futures-read.js';
// 期货只读端点。list 与默认 detail 保持旧响应（任务页与公共行情抽屉在用）；
// 独立期货页用 detail?view=tab 取区间日线、主连映射、品种仓单与库存的分区投影。
export const futuresRoutes={
 async list({pool}: {pool:pg.Pool}) {
 const rows=await pool.query(`SELECT c.*,i.code,i.name,
 (SELECT max(bar_date)::text FROM market_bar b WHERE b.instrument_id=i.id AND freq='futures_day') latest_date
 FROM market_futures_contract c JOIN market_instrument i ON i.id=c.instrument_id ORDER BY c.commodity_code,c.contract_kind,i.code`);
 const coverage=await pool.query(`SELECT *,target_date::text AS target_date,latest_date::text AS latest_date FROM futures_sync_coverage WHERE target_date=(SELECT max(target_date) FROM futures_sync_coverage) ORDER BY product_code,dataset`);
 return {data:{contracts:rows.rows,coverage:coverage.rows}};
 },
 async detail({pool,params,query}: {pool:pg.Pool;params:Record<string,string>;query:URLSearchParams}) {
 const code=params.code!;
 const view=query.get('view');
 if(view!==null&&view!=='tab')throw apiErrors.badRequest('view 仅支持 tab');
 // 独立页投影：按日期区间取日线，映射/仓单/库存各带状态；旧响应与旧 receipts 语义不变。
 if(view==='tab')return {data:await readFuturesTab(pool,code,query)};
 const limit=Number(query.get('limit')??'100');
 if(!Number.isInteger(limit)||limit<1||limit>1000)throw apiErrors.badRequest('limit须为1–1000');
 const instrument=(await pool.query('SELECT id::text,code,name FROM market_instrument WHERE code=$1 AND kind=\'futures\'',[code])).rows[0];
 if(!instrument)throw apiErrors.notFound('期货标的不存在');
 const bars=await pool.query(`SELECT b.bar_date::text,b.open,b.high,b.low,b.close,b.volume,b.turnover,b.adjustment,b.channel,b.fetched_at,d.settlement,d.prev_settlement,d.open_interest
 FROM market_bar b LEFT JOIN market_futures_daily_detail d ON d.instrument_id=b.instrument_id AND d.trade_date=b.bar_date
 WHERE b.instrument_id=$1 AND b.freq='futures_day' ORDER BY b.bar_date DESC LIMIT $2`,[instrument.id,limit]);
 const mapping=await pool.query(`SELECT r.*,i.code underlying_code FROM market_futures_roll r JOIN market_instrument i ON i.id=r.underlying_instrument_id WHERE r.continuous_instrument_id=$1 ORDER BY trade_date DESC LIMIT $2`,[instrument.id,limit]);
 const receipts=await pool.query(`SELECT * FROM futures_receipt_observation WHERE external_code=$1 ORDER BY report_date DESC LIMIT $2`,[code,limit]);
 // 旧响应原样保留，另附合约元数据（报价单位等）：公共行情抽屉据此显示已知单位并链接到独立期货页。
 const contract=(await pool.query(`SELECT commodity_code,contract_kind,contract_month,exchange,price_unit,trade_unit,multiplier,tick_size,last_trade_date::text AS last_trade_date,source FROM market_futures_contract WHERE instrument_id=$1`,[instrument.id])).rows[0]??null;
 return {data:{instrument,bars:bars.rows,mapping:mapping.rows,receipts:receipts.rows,contract}};
 }
};
