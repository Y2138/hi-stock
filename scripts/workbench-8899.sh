#!/usr/bin/env bash
# 8899 单实例（Go + DuckDB + SQLite WAL 双引擎）的预检、启动、热更新与监视。
set -uo pipefail
umask 077
cd "$(dirname "$0")/.." || exit 1
ROOT="$(pwd)"
ENV_FILE="${ENV_FILE:-$ROOT/.env.local}"
RUN_DIR="$ROOT/.build/workbench-8899"
LOG_FILE="$RUN_DIR/app.log"
APP_DIR="$ROOT/backend/public/app"
BACKEND_DIR="$ROOT/backend"
BIN_PATH="$BACKEND_DIR/bin/hi-stock-server"
DATA_DIR="${HISTOCK_DATA_DIR:-$BACKEND_DIR/data}"
HEALTH_URL="http://127.0.0.1:8899/api/health"
INSTANCE_URL="http://127.0.0.1:8899/api/workbench/instance"

setup_go_env() {
  export GOMODCACHE="${GOMODCACHE:-$(cd "$BACKEND_DIR" && go env GOMODCACHE)}"
  local go26_bin
  go26_bin="$(ls -d "$GOMODCACHE"/golang.org/toolchain@v0.0.1-go1.26.*/bin 2>/dev/null | head -n 1 || true)"
  if [ -n "$go26_bin" ]; then
    export PATH="$go26_bin:$PATH"
  fi
}

load_env() {
  if [ -f "$ENV_FILE" ]; then
    set -a
    # shellcheck disable=SC1090
    . "$ENV_FILE" || exit 1
    set +a
  fi
  export PORT=8899 SERVER_HOST=127.0.0.1 HOST_ADDR=127.0.0.1:8899
  export HISTOCK_DATA_DIR="$DATA_DIR"
  export WEB_STATIC_DIR="$APP_DIR"
  export WORKBENCH_MODE=takeover WORKBENCH_READONLY=0 WORKBENCH_SCHEDULER=on
  export WORKBENCH_WRITE_ENABLED=1
}

port_pid() { lsof -nP -iTCP:8899 -sTCP:LISTEN -t 2>/dev/null | head -1; }

static_asset() { grep -oE 'index-[A-Za-z0-9_-]+\.js' "$APP_DIR/index.html" 2>/dev/null | head -1; }

active_runs() {
  [ -n "$(port_pid)" ] || return 0
  node -e '
    async function fetchList(url) {
      try {
        const res = await fetch(url, { signal: AbortSignal.timeout(3000) });
        if (!res.ok) return [];
        const data = await res.json();
        return Array.isArray(data) ? data : (Array.isArray(data.items) ? data.items : []);
      } catch { return []; }
    }
    (async () => {
      const [agents, datas] = await Promise.all([
        fetchList("http://127.0.0.1:8899/api/job-runs?limit=50"),
        fetchList("http://127.0.0.1:8899/api/data-job-runs?limit=50"),
      ]);
      const active = [];
      for (const r of agents) {
        if (r.status === "running" || r.status === "prechecking") {
          active.push(`agent#${r.id}(${r.task_code || r.job_code || "unknown"}:${r.status})`);
        }
      }
      for (const r of datas) {
        if (r.status === "running" || r.status === "prechecking") {
          active.push(`data#${r.id}(${r.task_code || r.job_code || "unknown"}:${r.status})`);
        }
      }
      if (active.length) console.log(active.join(", "));
    })();
  ' 2>/dev/null || true
}

guard_active_runs() {
  local mode="${1:-guard}"
  local running
  running="$(active_runs)"
  [ -n "$running" ] || return 0
  case "$mode" in
    force)
      echo "[warn] 检测到在途任务（${running}），已指定 --force，继续强制重启"
      return 0
      ;;
    wait)
      echo "[wait] 检测到在途任务（${running}），等待全部完成后自动切换..."
      while :; do
        sleep 5
        running="$(active_runs)"
        if [ -z "$running" ]; then
          echo "[wait] 所有在途任务已结束，开始重启切换"
          return 0
        fi
      done
      ;;
    *)
      echo "[abort] 检测到在途任务，已阻止重启以避免中断：$running"
      echo "  - 仅改了前端：使用 npm run reload:web（零停机，不中断任务）"
      echo "  - 需重启后端并等待任务完成：使用 npm run reload:wait"
      echo "  - 确认要强行中断任务并重启：使用 npm run reload:force"
      return 1
      ;;
  esac
}

build_go_bin() {
  setup_go_env
  mkdir -p "$BACKEND_DIR/bin"
  echo "[go] 编译 hi-stock-server..."
  (cd "$BACKEND_DIR" && go build -o "$BIN_PATH.next" ./cmd/server) || return 1
  mv "$BIN_PATH.next" "$BIN_PATH"
}

verify_instance() {
  [ -n "$1" ] || return 1
  curl -fsS -m 5 "$INSTANCE_URL" | node -e '
    const info = JSON.parse(require("node:fs").readFileSync(0, "utf8"));
    if (info.service !== "asset-allocation" || String(info.pid) !== process.argv[1]) process.exit(1);
    if (process.argv[2] === "ready" && (!info.scheduler?.running || !info.can_write)) process.exit(1);
    console.log(`[verify] pid=${info.pid} database=${info.database} engine=${info.server_version} scheduler=${info.scheduler?.running}`);
  ' "$1" "${2:-identity}"
}

stop_app() {
  local pid="$1"
  if [ -z "$pid" ]; then echo "[app] 端口无监听，无需停止"; return 0; fi
  printf '[app] 停止 pid=%s，等待安全退出\n' "$pid"
  kill -TERM "$pid" || return 1
  local deadline=$(( $(date +%s) + 60 ))
  while kill -0 "$pid" 2>/dev/null || [ -n "$(port_pid)" ]; do
    if [ "$(date +%s)" -ge "$deadline" ]; then echo "[fail] 应用 60s 内未退出"; return 1; fi
    sleep 1
  done
  echo "[app] 旧进程已退出，8899 端口已释放"
}

start_app() {
  printf '[app] 启动 Go 双引擎服务，日志 %s\n' "$LOG_FILE"
  printf '\n=== go reload start %s ===\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >> "$LOG_FILE"
  local launcher
  launcher="$(node -e '
    const { spawn } = require("node:child_process");
    const child = spawn(process.argv[1], [
      "-addr", "127.0.0.1:8899",
      "-data", process.argv[2],
      "-static", process.argv[3],
      "-cron=true",
    ], {
      detached: true,
      stdio: ["ignore", 2, 2],
    });
    child.once("spawn", () => { child.unref(); console.log(child.pid); });
  ' "$BIN_PATH" "$DATA_DIR" "$APP_DIR" 2>> "$LOG_FILE")" || return 1
  local deadline=$(( $(date +%s) + 30 ))
  while :; do
    local pid
    pid="$(port_pid)"
    if [ -n "$pid" ] && verify_instance "$pid" ready 2>/dev/null; then
      return 0
    fi
    if ! kill -0 "$launcher" 2>/dev/null || [ "$(date +%s)" -ge "$deadline" ]; then
      kill -TERM "$launcher" 2>/dev/null || true
      printf '[fail] 8899 未就绪，请检查 %s\n' "$LOG_FILE"; return 1
    fi
    sleep 0.5
  done
}

reload_web() (
  load_env
  local next backup=""
  mkdir -p "$RUN_DIR" "$(dirname "$APP_DIR")" || exit 1
  mkdir "$RUN_DIR/reload.lock" 2>/dev/null || { echo '[fail] 已有工作台更新在执行'; exit 1; }
  next="$(mktemp -d "$RUN_DIR/web-next.XXXXXX")" || { rmdir "$RUN_DIR/reload.lock"; exit 1; }
  trap '[ ! -d "$next" ] || rm -rf -- "$next"; rmdir "$RUN_DIR/reload.lock"' EXIT
  trap 'exit 130' HUP INT TERM

  npm run web:build -- --outDir "$next" --emptyOutDir || exit 1
  if [ -d "$APP_DIR" ]; then backup="$(mktemp -d "$RUN_DIR/web-backup.XXXXXX")" || exit 1; fi
  if [ -n "$backup" ]; then
    mv "$APP_DIR" "$backup/app" || exit 1
    printf '[web] 上一构建备份：%s\n' "$backup/app"
  fi
  if ! mv "$next" "$APP_DIR"; then
    if [ -n "$backup" ]; then
      mv "$backup/app" "$APP_DIR" || exit 1
    fi
    exit 1
  fi
  printf '[reload-web] 完成（未重启后端进程，在途任务不受影响），静态文件 %s\n' "$(static_asset)"
)

reload() (
  local mode="guard"
  case "${1:-}" in
    --wait) mode="wait" ;;
    --force) mode="force" ;;
    "") ;;
    *) echo "未知参数：$1（支持 --wait | --force）"; exit 2 ;;
  esac
  load_env
  local old_pid backup=""
  # EXIT runs after function locals may have been unwound on Bash 3.2.
  next=""
  mkdir -p "$RUN_DIR" "$(dirname "$APP_DIR")" || exit 1
  mkdir "$RUN_DIR/reload.lock" 2>/dev/null || { echo '[fail] 已有工作台更新在执行'; exit 1; }
  next="$(mktemp -d "$RUN_DIR/web-next.XXXXXX")" || { rmdir "$RUN_DIR/reload.lock"; exit 1; }
  trap '[ ! -d "$next" ] || rm -rf -- "$next"; rmdir "$RUN_DIR/reload.lock"' EXIT
  trap 'exit 130' HUP INT TERM

  build_go_bin || exit 1
  npm run web:build -- --outDir "$next" --emptyOutDir || exit 1
  if [ ! -e "$DATA_DIR/oltp.db" ] && [ ! -e "$DATA_DIR/market.duckdb" ]; then
    if [ -n "$(port_pid)" ] || curl -fsS -m 2 "$HEALTH_URL" >/dev/null 2>&1; then
      echo '[fail] 8899 已在运行，拒绝在空路径初始化另一个数据库'; exit 1
    fi
    "$BIN_PATH" -init-empty -data "$DATA_DIR" || exit 1
    echo '[init] 空库已创建。设置扶摇凭据后执行 npm run data:init 查看进度。'
  fi
  "$BIN_PATH" -check -data "$DATA_DIR" -static "$next" || exit 1

  guard_active_runs "$mode" || exit 1

  old_pid="$(port_pid)"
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
  verify_instance "$(port_pid)" ready || exit 1
  printf '[reload] 完成，静态文件 %s\n' "$(static_asset)"
)

check() {
  load_env
  if [ ! -x "$BIN_PATH" ]; then
    build_go_bin || exit 1
  fi
  "$BIN_PATH" -check -data "$DATA_DIR" -static "$APP_DIR"
}

status() {
  load_env
  echo "pid=$(port_pid) listen=$(lsof -nP -iTCP:8899 -sTCP:LISTEN 2>/dev/null | tail -1)"
  echo "health=$(curl -s -m 3 "$HEALTH_URL")"
  echo "instance=$(curl -s -m 5 "$INSTANCE_URL")"
  echo "static=$(static_asset) build_at=$(stat -f '%Sm' "$APP_DIR/index.html" 2>/dev/null)"
  echo "data_size=$(du -sh "$DATA_DIR" 2>/dev/null | awk '{print $1}')"
}

fingerprint() {
  find backend web/src -type f \( -name '*.go' -o -name '*.sql' -o -name '*.vue' -o -name '*.ts' -o -name '*.css' -o -name '*.json' \) \
    -not -name '*_test.go' -not -name '*.test.ts' -not -path 'backend/data/*' -not -path 'backend/bin/*' -not -path '*/node_modules/*' -print0 2>/dev/null \
    | xargs -0 stat -f '%m %N' 2>/dev/null | sort | md5
}

watch() {
  load_env
  local stamp now
  stamp="$(fingerprint)"
  echo "[watch] 监视中：backend/ 与 web/src 变化后自动热更新（初始指纹 ${stamp:0:8}）"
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
  reload) reload "${2:-}" ;;
  reload-web) reload_web ;;
  check) check ;;
  watch) watch ;;
  status) status ;;
  *) echo "用法：$0 [reload [--wait|--force]|reload-web|check|watch|status]"; exit 2 ;;
esac
