#!/usr/bin/env bash
# 8899 单实例的预检、启动、热更新与监视。
set -uo pipefail
umask 077
cd "$(dirname "$0")/.." || exit 1
ROOT="$(pwd)"
ENV_FILE="${ENV_FILE:-$ROOT/.env.local}"
RUN_DIR="$ROOT/.build/workbench-8899"
LOG_FILE="$RUN_DIR/app.log"
APP_DIR="$ROOT/server/public/app"
IDLE_TIMEOUT="${IDLE_TIMEOUT:-300}"
HEALTH_URL="http://127.0.0.1:8899/api/health"
INSTANCE_URL="http://127.0.0.1:8899/api/workbench/instance"

load_env() {
  [ -f "$ENV_FILE" ] || { echo "[fail] 缺少环境文件 $ENV_FILE"; exit 1; }
  set -a
  # shellcheck disable=SC1090
  . "$ENV_FILE" || exit 1
  set +a
  : "${DATABASE_URL:?需要 DATABASE_URL}"
  # 与现网实例完全一致的运行开关：单实例、单调度、既有能力，不扩通知/备份/外采。
  export PORT=8899 SERVER_HOST=127.0.0.1
  export WORKBENCH_MODE=takeover WORKBENCH_TAKEOVER_DB=stock WORKBENCH_TAKEOVER_DB_OID=16384
  export WORKBENCH_TAKEOVER_CONFIRM=1 WORKBENCH_WRITE_ENABLED=1
  export WORKBENCH_WRITE_CAPABILITIES=settings,plan,collect
  export WORKBENCH_READONLY=0 WORKBENCH_SCHEDULER=on WORKBENCH_HTTP=on
  export WORKBENCH_DRAIN_DIR="${WORKBENCH_DRAIN_DIR:-/tmp}"
  export WEB_STATIC_DIR="$APP_DIR"
  export WORKBENCH_DISPATCH_SCOPE=
  export WORKBENCH_MARKET_EXECUTOR=llm WORKBENCH_SECTOR_EXECUTOR=llm
  export WORKBENCH_WATCH_EXECUTOR=llm WORKBENCH_POOL_REVIEW_EXECUTOR=llm
  export WORKBENCH_ANALYSIS_PIPELINE_DOMAINS=market
  export WORKBENCH_ANALYSIS_EVIDENCE_DOMAINS=
  export WORKBENCH_ANALYSIS_SCHEDULED_DOMAINS=
  export WORKBENCH_NOTIFY_WORKER=0 WORKBENCH_BACKUP_ENABLED=0 WORKBENCH_RESTORE_ENABLED=0
}

port_pid() { lsof -nP -iTCP:8899 -sTCP:LISTEN -t 2>/dev/null | head -1; }

static_asset() { grep -oE 'index-[A-Za-z0-9_-]+\.js' "$APP_DIR/index.html" 2>/dev/null | head -1; }

db_psql_like() {
  node -e '
    const { Client } = require("pg");
    (async () => {
      const c = new Client({ connectionString: process.env.DATABASE_URL, connectionTimeoutMillis: 5000,
        statement_timeout: 5000, options: "-c default_transaction_read_only=on" });
      await c.connect();
      const r = await c.query(process.argv[1]);
      console.log(JSON.stringify(r.rows));
      await c.end();
    })().catch(() => { console.error("数据库只读检查失败"); process.exit(1); });
  ' "$1"
}

drain_on() {
  touch "$WORKBENCH_DRAIN_DIR/workbench-drain.all"
}
drain_off() {
  rm -f "$WORKBENCH_DRAIN_DIR/workbench-drain.all" || return 1
  echo "[drain] 已恢复领取"
}

active_runs() {
  db_psql_like "select count(*)::int as n from job_run where status in ('acquiring','running','committing')"
}

wait_idle() {
  local deadline=$(( $(date +%s) + IDLE_TIMEOUT ))
  while :; do
    local out
    out="$(active_runs)" || {
      echo "[fail] 无法核对在途运行，放弃本次切换"; return 1; }
    local n
    n="$(printf '%s' "$out" | sed -E 's/^\[\{"n":([0-9]+)\}\]$/\1/')"
    if [ "$n" = "0" ]; then echo "[idle] 无在途运行，可以切换"; return 0; fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      printf '[fail] 等待在途运行超时（仍在途 %s 条），现有进程继续服务\n' "$n"; return 1; fi
    sleep 3
  done
}

stop_app() {
  local pid="$1"
  if [ -z "$pid" ]; then echo "[app] 端口无监听，无需停止"; return 0; fi
  [ "$(port_pid)" = "$pid" ] && verify_instance "$pid" >/dev/null || {
    echo '[fail] 8899 进程已变化，取消切换'; return 1; }
  printf '[app] 停止 pid=%s，等待安全退出\n' "$pid"
  kill -TERM "$pid" || return 1
  local deadline=$(( $(date +%s) + 90 ))
  while [ -n "$(port_pid)" ]; do
    if [ "$(date +%s)" -ge "$deadline" ]; then echo "[fail] 应用 90s 内未退出"; return 1; fi
    sleep 1
  done
  echo "[app] 旧进程已退出，8899 端口已释放"
}

start_app() {
  printf '[app] 启动，日志 %s\n' "$LOG_FILE"
  printf '\n=== reload start %s ===\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >> "$LOG_FILE"
  local launcher
  launcher="$(node -e '
    const { spawn } = require("node:child_process");
    const child = spawn(process.execPath, ["--import", "tsx", "scripts/workbench-start.ts"], {
      detached: true, stdio: ["ignore", 2, 2],
    });
    child.once("spawn", () => { child.unref(); console.log(child.pid); });
  ' 2>> "$LOG_FILE")" || return 1
  local deadline=$(( $(date +%s) + 120 ))
  while :; do
    if verify_instance "$(port_pid)" 2>/dev/null; then
      return 0
    fi
    if ! kill -0 "$launcher" 2>/dev/null || [ "$(date +%s)" -ge "$deadline" ]; then
      kill -TERM "$launcher" 2>/dev/null || true
      printf '[fail] 8899 未就绪，请检查 %s\n' "$LOG_FILE"; return 1
    fi
    sleep 1
  done
}

verify_instance() {
  [ -n "$1" ] || return 1
  curl -fsS -m 5 "$INSTANCE_URL" | node -e '
    const info = JSON.parse(require("node:fs").readFileSync(0, "utf8"));
    if (info.service !== "asset-allocation" || String(info.pid) !== process.argv[1]
        || info.database !== process.env.WORKBENCH_TAKEOVER_DB
        || info.database_oid !== process.env.WORKBENCH_TAKEOVER_DB_OID) process.exit(1);
    if (process.argv[2] === "ready" && (!info.scheduler?.running || !info.can_write)) process.exit(1);
    console.log(`[verify] pid=${info.pid} database=${info.database} oid=${info.database_oid} scheduler=${info.scheduler?.declared}`);
  ' "$1" "${2:-identity}"
}

reload() (
  load_env
  local old_pid next backup="" drained=0
  mkdir -p "$RUN_DIR" "$(dirname "$APP_DIR")" || exit 1
  mkdir "$RUN_DIR/reload.lock" 2>/dev/null || { echo '[fail] 已有工作台更新在执行'; exit 1; }
  next="$(mktemp -d "$RUN_DIR/web-next.XXXXXX")" || { rmdir "$RUN_DIR/reload.lock"; exit 1; }
  trap 'if [ "$drained" = 1 ]; then drain_off; fi; [ ! -d "$next" ] || rm -rf -- "$next"; rmdir "$RUN_DIR/reload.lock"' EXIT
  trap 'exit 130' HUP INT TERM

  old_pid="$(port_pid)"
  if [ -n "$old_pid" ]; then
    verify_instance "$old_pid" || { echo '[fail] 8899 监听者与目标工作台不符'; exit 1; }
  fi
  npm run web:build -- --outDir "$next" --emptyOutDir || exit 1
  WEB_STATIC_DIR="$next" npm run workbench:start -- --check || exit 1

  [ ! -e "$WORKBENCH_DRAIN_DIR/workbench-drain.all" ] || { echo '[fail] 工作台已有全局停领标记'; exit 1; }
  drain_on || exit 1
  drained=1
  echo '[drain] 已停领，等待已领取的任务结束'
  wait_idle || exit 1
  if [ -d "$APP_DIR" ]; then backup="$(mktemp -d "$RUN_DIR/web-backup.XXXXXX")" || exit 1; fi
  stop_app "$old_pid" || exit 1
  if [ -n "$backup" ]; then
    mv "$APP_DIR" "$backup/app" || exit 1
    printf '[web] 上一构建备份：%s\n' "$backup/app"
  fi
  if ! mv "$next" "$APP_DIR" || ! start_app; then
    if [ -n "$backup" ]; then
      if [ -d "$APP_DIR" ]; then mv "$APP_DIR" "$next" || exit 1; fi
      mv "$backup/app" "$APP_DIR" || exit 1
    fi
    exit 1
  fi
  drain_off || exit 1
  drained=0
  verify_instance "$(port_pid)" ready || exit 1
  printf '[reload] 完成，静态文件 %s\n' "$(static_asset)"
)

check() {
  load_env
  npm run workbench:start -- --check
}

status() {
  load_env
  echo "pid=$(port_pid) listen=$(lsof -nP -iTCP:8899 -sTCP:LISTEN 2>/dev/null | tail -1)"
  echo "health=$(curl -s -m 3 "$HEALTH_URL")"
  echo "instance=$(curl -s -m 5 "$INSTANCE_URL")"
  echo "static=$(static_asset) build_at=$(stat -f '%Sm' "$APP_DIR/index.html" 2>/dev/null)"
  echo "in_flight=$(active_runs)"
}

fingerprint() {
  find server web/src -type f \( -name '*.ts' -o -name '*.vue' -o -name '*.css' -o -name '*.json' \) \
    -not -name '*.test.ts' -not -path 'server/public/*' -not -path '*/node_modules/*' -print0 2>/dev/null \
    | xargs -0 stat -f '%m %N' 2>/dev/null | sort | md5
}

watch() {
  load_env
  local stamp now
  stamp="$(fingerprint)"
  echo "[watch] 监视中：server/ 与 web/src 变化后自动排空热更新（初始指纹 ${stamp:0:8}）"
  while :; do
    sleep 3
    now="$(fingerprint)"
    [ "$now" = "$stamp" ] && continue
    sleep 2
    stamp="$(fingerprint)"
    echo "[watch] 检测到变化 $(date -u +%Y-%m-%dT%H:%M:%SZ)，开始热更新"
    if bash "$ROOT/scripts/workbench-8899.sh" reload; then echo "[watch] 热更新成功"; else echo "[watch] 热更新失败，请检查上面的错误"; fi
    stamp="$(fingerprint)"
  done
}

case "${1:-status}" in
  reload) reload ;;
  check) check ;;
  watch) watch ;;
  status) status ;;
  *) echo "用法：$0 [reload|check|watch|status]"; exit 2 ;;
esac
