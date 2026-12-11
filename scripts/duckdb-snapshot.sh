#!/usr/bin/env bash
# DuckDB / SQLite 事实源整包冷备份与还原。
#
# 用法：
#   scripts/duckdb-snapshot.sh backup  [输出目录]   # 停服后打包 backend/data 全套
#   scripts/duckdb-snapshot.sh restore <快照包>     # 还原到 backend/data（会覆盖）
#   scripts/duckdb-snapshot.sh verify  <快照包>     # 只校验包完整性，不落盘
#
# 约定：
#   - backend/data/ 的 market.duckdb、oltp.db、blobs/ 必须成套保存，缺一不可。
#   - DuckDB 单写进程锁：backup 前必须停掉 8899 的写实例，否则打包会得到不一致状态。
#   - restore 前同样必须停服；还原是覆盖写，属于 AGENTS.md 第八节需用户确认的操作。
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DATA_DIR="${ROOT}/backend/data"
DEFAULT_OUT="${ROOT}/private-backups/duckdb-snapshots"

usage() {
  sed -n '2,12p' "$0" | sed 's/^# \{0,1\}//'
  exit 2
}

check_stopped() {
  if lsof -nP -iTCP:8899 -sTCP:LISTEN >/dev/null 2>&1; then
    echo "错误：8899 仍在监听，请先停掉服务（DuckDB 单写进程锁）。" >&2
    exit 1
  fi
}

cmd_backup() {
  local out="${1:-$DEFAULT_OUT}"
  mkdir -p "$out"
  check_stopped
  for f in market.duckdb oltp.db blobs; do
    [ -e "${DATA_DIR}/${f}" ] || { echo "错误：缺少 ${DATA_DIR}/${f}" >&2; exit 1; }
  done
  local ts name tmp
  ts="$(date +%Y%m%d-%H%M%S)"
  name="data-${ts}.tar.zst"
  tmp="${out}/.${name}.partial"
  echo "打包 ${DATA_DIR} -> ${out}/${name}"
  tar -C "$(dirname "$DATA_DIR")" -cSf - "$(basename "$DATA_DIR")" | zstd -T0 -19 -q -o "$tmp"
  mv "$tmp" "${out}/${name}"
  ( cd "$out" && shasum -a 256 "$name" > "${name}.sha256" )
  echo "完成：${out}/${name}"
  cat "${out}/${name}.sha256"
}

cmd_verify() {
  local pkg="${1:?缺少快照包路径}"
  [ -f "$pkg" ] || { echo "错误：找不到 ${pkg}" >&2; exit 1; }
  if [ -f "${pkg}.sha256" ]; then
    ( cd "$(dirname "$pkg")" && shasum -a 256 -c "$(basename "${pkg}").sha256" )
  else
    echo "警告：没有配套 .sha256，跳过校验"
  fi
  zstd -tq "$pkg" && echo "zstd 完整性 OK"
  echo "包内文件："
  tar -tf "$pkg" | head -10
  for need in data/market.duckdb data/oltp.db data/blobs; do
    tar -tf "$pkg" | grep -qx "${need}\(/\)\?" || { echo "错误：包内缺少 ${need}" >&2; exit 1; }
  done
  echo "三件套（market.duckdb / oltp.db / blobs）齐全"
}

cmd_restore() {
  local pkg="${1:?缺少快照包路径}"
  cmd_verify "$pkg" >/dev/null
  check_stopped
  local bak="${DATA_DIR}.before-restore-$(date +%Y%m%d-%H%M%S)"
  echo "现有数据先挪到 ${bak}"
  mv "$DATA_DIR" "$bak"
  mkdir -p "$(dirname "$DATA_DIR")"
  tar -C "$(dirname "$DATA_DIR")" --strip-components=1 -xf <(zstd -dc "$pkg")
  echo "还原完成，原数据保留在 ${bak}（确认无误后手动删除）"
}

case "${1:-}" in
  backup)  shift; cmd_backup "$@" ;;
  restore) shift; cmd_restore "$@" ;;
  verify)  shift; cmd_verify "$@" ;;
  *) usage ;;
esac