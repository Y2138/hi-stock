// 期货合约剔除名单：登记不再拉取的合约、查看当前名单。
// 只改"拉不拉"，不动已存历史；需要连历史一起清时另走显式参数。
import pg from "pg";
import { excludeFuturesContracts, loadFuturesExclusions } from "../server/datasource/futures-service.js";

const args = process.argv.slice(2);
const valueOf = (flag: string): string | null => {
  const index = args.indexOf(flag);
  return index >= 0 ? args[index + 1] ?? null : null;
};
const pool = new pg.Pool({ connectionString: process.env.DATABASE_URL });
try {
  const codes = (valueOf("--add") ?? "").split(",").map((code) => code.trim()).filter(Boolean);
  if (codes.length > 0) {
    const reason = valueOf("--reason") ?? "上游日线始终取不到，按运维剔除";
    const result = await excludeFuturesContracts(pool, { codes, reason, createdBy: valueOf("--by") ?? "operator" });
    console.log(`已登记 ${result.added} 个合约：${codes.join("、")}（原因：${reason}）`);
  }
  const current = [...await loadFuturesExclusions(pool)].sort();
  console.log(`当前剔除名单 ${current.length} 个：${current.join("、") || "（空）"}`);
} finally {
  await pool.end();
}
