import type pg from "pg";

export type SystemSettingsDb = Pick<pg.Pool | pg.PoolClient, "query">;

export interface SystemSettings {
  hithink_api_key_configured: boolean;
  updated_at: string;
}

const SAFE_COLUMNS = `
  (hithink_api_key IS NOT NULL AND length(hithink_api_key) > 0) AS hithink_api_key_configured,
  updated_at`;

export async function getSystemSettings(db: SystemSettingsDb): Promise<SystemSettings> {
  const result = await db.query<SystemSettings>(
    `SELECT ${SAFE_COLUMNS} FROM system_setting WHERE singleton = true`,
  );
  const row = result.rows[0];
  // 空库还没有单例行时按"未配置"返回，读取接口不应报错。
  return row ?? { hithink_api_key_configured: false, updated_at: new Date(0).toISOString() };
}

/** 仅供 datasource 服务端认证使用；不得把返回值放入 API、日志或审计。 */
export async function getHithinkApiKey(db: SystemSettingsDb): Promise<string | null> {
  const result = await db.query<{ hithink_api_key: string | null }>(
    "SELECT hithink_api_key FROM system_setting WHERE singleton = true",
  );
  return result.rows[0]?.hithink_api_key?.trim() || null;
}

export async function updateHithinkApiKey(
  db: SystemSettingsDb,
  apiKey: string | null,
): Promise<SystemSettings> {
  // 空库没有单例行时先建行，否则 UPDATE 影响 0 行会静默"成功"。
  const result = await db.query<SystemSettings>(
    `INSERT INTO system_setting (singleton, hithink_api_key, updated_at)
     VALUES (true, $1, now())
     ON CONFLICT (singleton) DO UPDATE
       SET hithink_api_key = EXCLUDED.hithink_api_key, updated_at = now()
     RETURNING ${SAFE_COLUMNS}`,
    [apiKey],
  );
  return result.rows[0]!;
}
