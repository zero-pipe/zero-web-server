#!/usr/bin/env bash
# reset_data.sh — 大改动前清空并重建 ZWS 依赖的数据（MySQL / Redis / MQTT / MinIO）
#
# 用法（从任意目录运行均可）：
#   bash tools/reset_data.sh                 # 清 MySQL(zws 库，删后重建) + Redis(db) + 备份；MQTT/MinIO 仅提示
#   bash tools/reset_data.sh --all           # 再加 MQTT(清主题) + MinIO(清 bucket)，逐项交互确认
#   bash tools/reset_data.sh --check         # 只检查连接和配置，不改动任何数据
#   bash tools/reset_data.sh --all --force --no-backup   # 全清、不确认、不备份（危险，仅测试库）
#
# 数据源：configs/config.yaml（可用 CONFIG 环境变量指向别的配置；config.local.yaml 的覆盖需通过环境变量传入）。
# 密码等敏感值优先读环境变量：MYSQL_PASSWORD / REDIS_PASSWORD / MQTT_USERNAME / MQTT_PASSWORD /
# MINIO_ACCESS_KEY / MINIO_SECRET_KEY（与 Go 服务的环境变量覆盖约定一致）。
#
# 依赖：mysql/mysqldump/redis-cli/mc/mosquitto_pub（缺哪个就跳过对应组件并提示；MySQL 客户端必需）。
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
CONFIG="${CONFIG:-$ROOT/configs/config.yaml}"
BACKUP_DIR="${BACKUP_DIR:-$ROOT/.dev/backups}"
INIT_SQL="$ROOT/sql/init_zws_mysql.sql"
STAMP="$(date +%Y%m%d_%H%M%S)"

ALL=0; FORCE=0; NO_BACKUP=0; CHECK_ONLY=0; YES=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --all) ALL=1 ;;
    --force|-y) FORCE=1; YES=1 ;;
    --no-backup) NO_BACKUP=1 ;;
    --check|check) CHECK_ONLY=1 ;;
    --help|-h) sed -n '2,20p' "$0"; exit 0 ;;
    *) echo "未知参数: $1" >&2; exit 2 ;;
  esac
  shift
done

C_RED=$'\033[31m'; C_YEL=$'\033[33m'; C_GRN=$'\033[32m'; C_CYA=$'\033[36m'; C_OFF=$'\033[0m'
info() { printf '%s\n' "${C_CYA}$*${C_OFF}"; }
ok()   { printf '%s\n' "${C_GRN}$*${C_OFF}"; }
warn() { printf '%s\n' "${C_YEL}$*${C_OFF}"; }
err()  { printf '%s\n' "${C_RED}$*${C_OFF}" >&2; }

# ---- 极简 YAML 读取：取顶层键下第一层 "key: value"（去掉行内注释与引号） ----
yaml_get() {
  local file="$1" key="$2" val
  val="$(awk -v k="$key" '
    $0 ~ "^"k":" { sub("^[^:]*:[[:space:]]*", ""); sub(/[[:space:]]+#.*$/, "");
      gsub(/^["'\'' ]+|["'\'' ]+$/, ""); print; exit }' "$file" 2>/dev/null)"
  printf '%s' "$val"
}
# 从嵌套段读值：先定位 section 行，再在段内找 key（配置里 mysql/redis 段在本项目均存在）
cfg() {
  local val
  if [[ "$1" == *.* ]]; then
    local section="${1%%.*}" key="${1#*.}"
    val="$(awk -v s="$section" -v k="$key" '
      $0 ~ "^"s":" { sec=1; next }
      sec && /^[^[:space:]#]/ { sec=0 }
      sec && $0 ~ "^[[:space:]]+"k":" { sub("^[^:]*:[[:space:]]*", ""); sub(/[[:space:]]+#.*$/, "");
        gsub(/^["'\'' ]+|["'\'' ]+$/, ""); print; exit }' "$CONFIG" 2>/dev/null)"
  else
    val="$(yaml_get "$CONFIG" "$1")"
  fi
  printf '%s' "$val"
}
# 环境变量名 -> 值（先取环境变量，为空再读配置）
env_or_cfg() { local e="$1" c="$2" v; v="$(printenv "$e" 2>/dev/null || true)"; [[ -n "$v" ]] && printf '%s' "$v" || cfg "$c"; }

# Windows/Git Bash 下 mysql 客户端常不在 PATH，按常见安装路径兜底
for d in "/d/Program Files/mysql-8.0.34-winx64/bin" /c/mysql*/bin /d/mysql*/bin; do
  [[ -d "$d" ]] && PATH="$PATH:$d"
done

# ---- 安全检查：只允许删本机/本地网地址，生产库需显式改环境变量 ----
assert_local() {
  local label="$1" host="$2"
  case "$host" in
    127.0.0.1|localhost|::1|192.168.*|10.*|172.1[6-9].*|172.2[0-9].*|172.30.*|172.31.*) return 0 ;;
    *) err "拒绝删除非本机/内网地址的 $label ($host)；确认要清生产库请人工操作。"; exit 3 ;;
  esac
}
confirm() {
  local prompt="$1"
  [[ $FORCE -eq 1 || $YES -eq 1 ]] && return 0
  printf '%s [输入 yes 继续]: ' "$prompt" >&2
  local answer; read -r answer || true
  [[ "$answer" == "yes" ]] || { warn "已跳过"; return 1; }
}

if [[ ! -f "$CONFIG" ]]; then err "找不到配置: $CONFIG（可用 CONFIG=路径 指定）"; exit 2; fi
[[ -f "$INIT_SQL" ]] || { err "找不到建表脚本: $INIT_SQL"; exit 2; }

MYSQL_HOST="$(env_or_cfg MYSQL_HOST mysql.host)"; MYSQL_HOST="${MYSQL_HOST:-127.0.0.1}"
MYSQL_PORT="$(env_or_cfg MYSQL_PORT mysql.port)"; MYSQL_PORT="${MYSQL_PORT:-3306}"
MYSQL_USER="$(env_or_cfg MYSQL_USER mysql.user)"; MYSQL_USER="${MYSQL_USER:-root}"
MYSQL_PASSWORD="$(env_or_cfg MYSQL_PASSWORD mysql.password)"
MYSQL_DB="$(env_or_cfg MYSQL_DATABASE mysql.database)"; MYSQL_DB="${MYSQL_DB:-zws}"
REDIS_HOST="$(env_or_cfg REDIS_HOST redis.host)"; REDIS_HOST="${REDIS_HOST:-127.0.0.1}"
REDIS_PORT="$(env_or_cfg REDIS_PORT redis.port)"; REDIS_PORT="${REDIS_PORT:-6379}"
REDIS_PASSWORD="$(env_or_cfg REDIS_PASSWORD redis.password)"
REDIS_DB="$(env_or_cfg REDIS_DB redis.database)"; REDIS_DB="${REDIS_DB:-0}"
MQTT_TOPIC_PREFIX="$(env_or_cfg MQTT_TOPIC_PREFIX zws_mqtt_config.topic_prefix)"
MQTT_TOPIC_PREFIX="${MQTT_TOPIC_PREFIX:-zws/events}"
MQTT_BROKER="$(env_or_cfg MQTT_BROKER mqtt.broker)"
MQTT_USERNAME="${MQTT_USERNAME:-}"
MQTT_PASSWORD="${MQTT_PASSWORD:-}"
MINIO_ENDPOINT="$(env_or_cfg MINIO_ENDPOINT zws_object_store_config.endpoint)"
MINIO_BUCKET="$(env_or_cfg MINIO_BUCKET zws_object_store_config.bucket)"
MINIO_ACCESS_KEY="${MINIO_ACCESS_KEY:-}"
MINIO_SECRET_KEY="${MINIO_SECRET_KEY:-}"

MYSQL=(mysql -h"$MYSQL_HOST" -P"$MYSQL_PORT" -u"$MYSQL_USER")
[[ -n "$MYSQL_PASSWORD" ]] && MYSQL+=(-p"$MYSQL_PASSWORD")
DUMP=(mysqldump -h"$MYSQL_HOST" -P"$MYSQL_PORT" -u"$MYSQL_USER")
[[ -n "$MYSQL_PASSWORD" ]] && DUMP+=(-p"$MYSQL_PASSWORD")
RCLI=(redis-cli -h "$REDIS_HOST" -p "$REDIS_PORT")
[[ -n "$REDIS_PASSWORD" ]] && RCLI+=(-a "$REDIS_PASSWORD" --no-auth-warning)
RCLI+=(-n "$REDIS_DB")

assert_local "MySQL" "$MYSQL_HOST"
assert_local "Redis" "$REDIS_HOST"

info "=== ZWS 数据清空/重建 (${STAMP}) ==="
echo "  配置:        $CONFIG"
echo "  MySQL:       $MYSQL_USER@$MYSQL_HOST:$MYSQL_PORT/$MYSQL_DB"
echo "  Redis:       db$REDIS_DB @ $REDIS_HOST:$REDIS_PORT"
echo "  MQTT topic:  ${MQTT_TOPIC_PREFIX:-未配置}/#  (仅 --all)"
echo "  MinIO:       ${MINIO_ENDPOINT:-未配置} / ${MINIO_BUCKET:-未配置}  (仅 --all)"
echo "  模式:        all=$ALL force=$FORCE backup=$([[ $NO_BACKUP -eq 1 ]] && echo no || echo yes)"

for c in mysql mysqldump redis-cli; do command -v "$c" >/dev/null || { err "缺少必需命令: $c"; exit 2; }; done

mysql_ok=0; "${MYSQL[@]}" -e 'SELECT 1' >/dev/null 2>&1 && mysql_ok=1 || err "MySQL 连接失败"
redis_ok=0; "${RCLI[@]}" PING 2>/dev/null | grep -qi 'PONG' && redis_ok=1 || err "Redis 连接失败"
if [[ $CHECK_ONLY -eq 1 ]]; then
  echo "MySQL=$mysql_ok Redis=$redis_ok"
  [[ $mysql_ok -eq 1 && $redis_ok -eq 1 ]] && ok "连接检查通过（未改动数据）" || err "连接检查失败"
  exit $((1 - mysql_ok * redis_ok))
fi

# ---- 防止误删：确认库里是 ZWS 的表 ----
if [[ $mysql_ok -eq 1 ]]; then
  table_count="$("${MYSQL[@]}" -N -e "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='$MYSQL_DB' AND table_name LIKE 'zws_%'" 2>/dev/null)"
  all_tables="$("${MYSQL[@]}" -N -e "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='$MYSQL_DB'" 2>/dev/null)"
  echo "  库内容:      $all_tables 张表（其中 zws_* $table_count 张）"
  if [[ "$table_count" -lt 10 ]]; then
    err "zws_* 表不足 10 张，疑似选错库；拒绝清空。"; exit 3
  fi
fi

if [[ $FORCE -ne 1 ]]; then
  warn "!!! 将删除 MySQL 库 '$MYSQL_DB'（全部表）并清空 Redis db$REDIS_DB：$([[ $ALL -eq 1 ]] && echo '以及 MQTT 主题和 MinIO bucket 内所有对象' || echo 'MQTT/MinIO 不动')"
  confirm "确认继续吗？" || exit 0
fi

mkdir -p "$BACKUP_DIR"

# ---- 1) MySQL: 备份 -> DROP DATABASE -> CREATE -> init SQL ----
if [[ $mysql_ok -eq 1 ]]; then
  if [[ $NO_BACKUP -eq 0 ]]; then
    info "-- 备份 MySQL $MYSQL_DB ..."
    "${DUMP[@]}" --single-transaction --routines --events --databases "$MYSQL_DB" > "$BACKUP_DIR/${MYSQL_DB}_${STAMP}.sql"
    [[ -s "$BACKUP_DIR/${MYSQL_DB}_${STAMP}.sql" ]] && ok "备份: $BACKUP_DIR/${MYSQL_DB}_${STAMP}.sql" || { err "备份为空，中止"; exit 1; }
  else
    warn "-- 跳过 MySQL 备份 (--no-backup)"
  fi
  info "-- 重建 MySQL $MYSQL_DB ..."
  "${MYSQL[@]}" -e "DROP DATABASE IF EXISTS \`$MYSQL_DB\`; CREATE DATABASE \`$MYSQL_DB\` DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;" || { err "MySQL 重建失败"; exit 1; }
  "${MYSQL[@]}" "$MYSQL_DB" < "$INIT_SQL" || { err "init SQL 执行失败"; exit 1; }
  count="$("${MYSQL[@]}" -N -e "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='$MYSQL_DB' AND table_name LIKE 'zws_%'" 2>/dev/null)"
  ok "MySQL 重建完成：$count 张 zws_* 表"
fi

# ---- 2) Redis: 备份 RDB -> FLUSHDB ----
if [[ $redis_ok -eq 1 ]]; then
  if [[ $NO_BACKUP -eq 0 ]]; then
    info "-- 备份 Redis db$REDIS_DB ..."
    if "${RCLI[@]}" BGSAVE >/dev/null 2>&1; then
      for _ in 1 2 3 4 5 6 7 8 9 10; do
        "${RCLI[@]}" INFO persistence 2>/dev/null | grep -q 'rdb_bgsave_in_progress:0' && break
        sleep 1
      done
    fi
    "${RCLI[@]}" --rdb "$BACKUP_DIR/redis_db${REDIS_DB}_${STAMP}.rdb" >/dev/null 2>&1 && ok "备份: $BACKUP_DIR/redis_db${REDIS_DB}_${STAMP}.rdb" || warn "Redis 备份失败（继续清空）"
  fi
  info "-- 清空 Redis db$REDIS_DB ..."
  "${RCLI[@]}" FLUSHDB >/dev/null && ok "Redis 已清空" || err "Redis 清空失败"
fi

# ---- 3) MQTT: 清空 topic_prefix 下的保留/队列消息 ----
if [[ $ALL -eq 1 ]]; then
  if command -v mosquitto_pub >/dev/null && [[ -n "$MQTT_BROKER" && -n "$MQTT_TOPIC_PREFIX" ]]; then
    hostport="${MQTT_BROKER#mqtt://}"; hostport="${hostport#tcp://}"; host="${hostport%%:*}"
    assert_local "MQTT" "$host"
    port=1883; [[ "$hostport" == *:* ]] && port="${hostport##*:}"
    args=(-h "$host" -p "$port" -t "$MQTT_TOPIC_PREFIX/#" -n -r -q 1)
    [[ -n "$MQTT_USERNAME" ]] && args+=(-u "$MQTT_USERNAME")
    [[ -n "$MQTT_PASSWORD" ]] && args+=(-P "$MQTT_PASSWORD")
    if confirm "清空 MQTT 主题 $MQTT_TOPIC_PREFIX/# 下所有 retained 消息？"; then
      info "-- 清空 MQTT retained 消息 ..."
      mosquitto_pub "${args[@]}" 2>&1 | head -5
      ok "MQTT 清理完成（retained）；持久会话队列请在 broker 管理界面确认"
    fi
  else
    warn "-- 跳过 MQTT：需要 mosquitto_pub + broker + topic_prefix（或在 --all 前手工清空 broker）"
  fi

  # ---- 4) MinIO: 清空 bucket 内对象，保留 bucket 本身 ----
  if command -v mc >/dev/null && [[ -n "$MINIO_ENDPOINT" && -n "$MINIO_BUCKET" ]]; then
    alias="zwsreset_$STAMP"
    mc alias set "$alias" "$MINIO_ENDPOINT" "$MINIO_ACCESS_KEY" "$MINIO_SECRET_KEY" >/dev/null 2>&1
    if confirm "清空 MinIO bucket '$MINIO_BUCKET' 中的所有对象（保留 bucket）？"; then
      info "-- 清空 MinIO bucket ..."
      mc rm --recursive --force "$alias/$MINIO_BUCKET/" 2>&1 | tail -3
      mc alias remove "$alias" >/dev/null 2>&1 || true
      ok "MinIO bucket 已清空"
    else
      mc alias remove "$alias" >/dev/null 2>&1 || true
    fi
  else
    warn "-- 跳过 MinIO：需要 mc (MinIO Client) + endpoint + bucket 配置"
  fi
else
  warn "-- MQTT/MinIO 未处理（加 --all 才会清理）"
fi

echo
ok "=== 完成 ==="
echo "  下一步：./tools/dev.sh restart 或重启服务；admin/admin 重新登录"
[[ $NO_BACKUP -eq 0 ]] && echo "  备份目录：$BACKUP_DIR（确认新结构无误后可删旧备份）"
