#!/usr/bin/env bash
# ==============================================================================
# deploy/persona-fork-deploy.sh
# 自有 Persona Fork（https://github.com/Lyinsun/persona）专属手动安全部署脚本
# ==============================================================================
#
# 设计目标与安全红线：
#   1. 只拉自有 Fork：默认仓库为脚本所在仓库根目录（可通过 --repo 或 PERSONA_FORK_REPO 覆盖），
#      默认远端 origin，默认分支 von/main（可用 --ref <branch|sha> 覆盖）。
#      执行前强制校验 origin 的 fetch 与 push URL 均精确指向 GitHub Lyinsun/persona；
#      若指向 nwverse/persona 或任何非白名单仓库，立即 Fail-Closed 拒跑（exit 3）。
#   2. 严格手动触发：--deploy 与 --rollback 必须显式传入 --confirm-manual；
#      同时拒绝在 CRON_RUNNING / BOTMUX_AUTO / PERSONA_AUTO_TRIGGER 环境下运行。
#   3. 四种互斥模式：
#        --build-only                       在排他锁保护的 worktree 编译并输出 BUILD_MANIFEST.json + SHA256SUMS
#        --dry-run                          编译 + 现网只读预检（阻断项不通过返回 exit 1，不改动现网）
#        --deploy --confirm-manual          确认停服 -> 版本化完整快照 -> 切换启动 -> 严格 180s 单调校验 -> 失败回滚
#        --rollback <dir> --confirm-manual  停服前全量校验快照 -> 确认停服建 pre-rollback 恢复点 -> 恢复目标快照 -> 校验
#   4. 零明文泄露：全程 umask 077；hub.json token 与通知密钥仅通过 fd/stdin 传递，
#      不出现在命令行参数或日志中；不输出 database_url 或凭证内容。
#
# 退出码约定：
#   0  成功
#   1  构建、预检、部署或回滚失败（终态异常时尝试停服并如实报告服务是否确认停止）
#   2  参数错误或非法选项组合
#   3  Fork 仓库地址白名单安全校验失败（Fail-Closed）
#   4  缺少 --confirm-manual 或命中自动调度防护闸门（Fail-Closed）
#   129/130/143  收到 HUP/INT/TERM 中断信号（关键数据库恢复区间内暂缓，区间结束或正常态按信号退出）
# ==============================================================================
set -euo pipefail
umask 077

# ---------- 默认配置 ----------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEFAULT_REPO="$(cd "$SCRIPT_DIR/.." && pwd)"
REPO="${PERSONA_FORK_REPO:-$DEFAULT_REPO}"
REMOTE="${PERSONA_FORK_REMOTE:-origin}"
REF="${PERSONA_FORK_REF:-von/main}"
PH="${PERSONA_HOME_DEPLOY:-$HOME/.persona-hub}"
HUB_URL="${PERSONA_HUB_URL:-http://127.0.0.1:18660}"
D2="${PERSONA_REMOTE_HOST:-devbox2}"
MACHINES_RAW="${PERSONA_MACHINES:-}"
MACHINES=()
parse_machines_raw() {
  local raw=$1 src=$2
  MACHINES=()
  [ -z "$raw" ] && return 0
  if [[ "$raw" == *$'\n'* ]] || [[ "$raw" == *$'\r'* ]]; then
    echo "ERROR: $src 禁止包含换行符（请使用空格分隔单行节点 ID 列表）" >&2
    exit 2
  fi
  read -r -a MACHINES <<<"$raw"
}
parse_machines_raw "$MACHINES_RAW" "PERSONA_MACHINES"
STATE="${PERSONA_FORK_DEPLOY_STATE:-$HOME/.local/state/persona-fork-deploy}"
WT=""
OUTPUT_DIR=""
BK_ROOT=""
KEEP="${PERSONA_BACKUP_KEEP:-5}"
DBS=(persona persona_manager)
LARK_ENV="${PERSONAL_LARK_ENV:-$HOME/.config/personal-lark-app.env}"
LARK_API="https://open.feishu.cn/open-apis"
EMAIL="${PERSONA_NOTIFY_EMAIL:-}"
VERIFY_TIMEOUT="${PERSONA_VERIFY_TIMEOUT:-180}"
VERIFY_INTERVAL="${PERSONA_VERIFY_INTERVAL:-5}"
MIN_FREE_KB="${PERSONA_MIN_FREE_KB:-2097152}"

# 允许在隔离单测中注入替身命令（绝不影响 Fork URL 与 --confirm-manual 安全闸门）
SYSTEMCTL_BIN="${PERSONA_SYSTEMCTL_BIN:-systemctl}"
CURL_BIN="${PERSONA_CURL_BIN:-curl}"
PGX_BIN="${PERSONA_PGX_BIN:-}"
SSH_BIN="${PERSONA_SSH_BIN:-ssh}"
SCP_BIN="${PERSONA_SCP_BIN:-scp}"
TEST_FAKE_BUILD="${PERSONA_TEST_FAKE_BUILD:-}"

export PATH="$HOME/.gvm/gos/go1.25.12/bin:$HOME/.nvm/versions/node/v22.22.2/bin:$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin"
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy || true
export GOSUMDB="sum.golang.org"
export GOFLAGS=""
export GOTOOLCHAIN="auto"
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
export DBUS_SESSION_BUS_ADDRESS="${DBUS_SESSION_BUS_ADDRESS:-unix:path=$XDG_RUNTIME_DIR/bus}"
export GIT_TERMINAL_PROMPT=0
export GIT_SSH_COMMAND="ssh -o BatchMode=yes -o ConnectTimeout=15"
export LC_ALL=C

SSH=("$SSH_BIN" -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=10 -o ServerAliveCountMax=3)
SCP=("$SCP_BIN" -q -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=10 -o ServerAliveCountMax=3)

# ---------- CLI 参数 ----------
MODE=""
ROLLBACK_DIR=""
CONFIRM_MANUAL=0
NOTIFY=1
FORCE=0
ALLOW_NON_ANCESTOR=0
NO_FETCH=0
SKIP_WEB=0
SKIP_REMOTE=0

usage() {
  cat <<'EOF'
用法：
  deploy/persona-fork-deploy.sh --build-only [选项]
  deploy/persona-fork-deploy.sh --dry-run [选项]
  deploy/persona-fork-deploy.sh --deploy --confirm-manual [选项]
  deploy/persona-fork-deploy.sh --rollback <backup_dir> --confirm-manual [选项]

选项：
  --repo <dir>             Fork 本地仓库路径（默认当前仓库根目录，可用 PERSONA_FORK_REPO 覆盖）
  --remote <name>          Git 远端名（默认 origin；强制校验指向 Lyinsun/persona）
  --ref <branch|sha>       目标分支或精确提交 SHA（默认 von/main）
  --worktree <dir>         隔离编译用 worktree 目录
  --output-dir <dir>       编译产物输出目录（仅 --build-only / --dry-run）
  --state-dir <dir>        日志/锁/构建缓存目录（默认 ~/.local/state/persona-fork-deploy）
  --persona-home <dir>     现网 Hub 数据目录（默认 ~/.persona-hub）
  --hub-url <url>          现网 Hub URL（默认 http://127.0.0.1:18660，可用 PERSONA_HUB_URL 覆盖）
  --machines "<id1 id2>"   需验活的 Hub 注册节点 ID 列表（也可用 PERSONA_MACHINES；--dry-run/--deploy/--rollback 必填）
  --no-fetch               不联网 fetch，直接使用本地 ref（仍校验 Fork URL）
  --skip-web               跳过前端构建（仅 --build-only / --dry-run）
  --skip-remote            跳过 devbox2 检查（仅 --dry-run）
  --force                  提交相同也强制重部署
  --allow-non-ancestor     允许部署非祖先提交
  --no-notify              禁用飞书通知
  --confirm-manual         明确确认人工手动执行（--deploy / --rollback 必填）
  -h, --help               显示此帮助
EOF
}

set_mode() {
  local want=$1
  if [ -n "$MODE" ]; then
    echo "ERROR: 模式参数互斥（已指定 --$MODE，不能同时指定 --$want）" >&2
    exit 2
  fi
  MODE="$want"
}

require_arg() {
  local opt=$1 val=${2:-}
  if [ -z "$val" ] || [[ "$val" == --* ]]; then
    echo "ERROR: 选项 $opt 缺少参数值" >&2
    exit 2
  fi
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --build-only) set_mode "build-only"; shift ;;
    --dry-run) set_mode "dry-run"; shift ;;
    --deploy) set_mode "deploy"; shift ;;
    --rollback)
      set_mode "rollback"
      require_arg "--rollback" "${2:-}"
      ROLLBACK_DIR="$2"
      shift 2
      ;;
    --confirm-manual) CONFIRM_MANUAL=1; shift ;;
    --repo) require_arg "$1" "${2:-}"; REPO="$2"; shift 2 ;;
    --remote) require_arg "$1" "${2:-}"; REMOTE="$2"; shift 2 ;;
    --ref) require_arg "$1" "${2:-}"; REF="$2"; shift 2 ;;
    --worktree) require_arg "$1" "${2:-}"; WT="$2"; shift 2 ;;
    --output-dir) require_arg "$1" "${2:-}"; OUTPUT_DIR="$2"; shift 2 ;;
    --state-dir) require_arg "$1" "${2:-}"; STATE="$2"; shift 2 ;;
    --persona-home) require_arg "$1" "${2:-}"; PH="$2"; shift 2 ;;
    --hub-url) require_arg "$1" "${2:-}"; HUB_URL="$2"; shift 2 ;;
    --machines)
      require_arg "$1" "${2:-}"
      MACHINES_RAW="$2"
      parse_machines_raw "$MACHINES_RAW" "--machines"
      shift 2
      ;;
    --no-fetch) NO_FETCH=1; shift ;;
    --skip-web) SKIP_WEB=1; shift ;;
    --skip-remote) SKIP_REMOTE=1; shift ;;
    --force) FORCE=1; shift ;;
    --allow-non-ancestor) ALLOW_NON_ANCESTOR=1; shift ;;
    --no-notify) NOTIFY=0; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "ERROR: 未知参数: $1" >&2; usage >&2; exit 2 ;;
  esac
done

if [ -z "$MODE" ]; then
  echo "ERROR: 必须指定一种模式（--build-only | --dry-run | --deploy | --rollback <dir>）" >&2
  usage >&2
  exit 2
fi

if [ "$MODE" = "deploy" ] && [ "$SKIP_WEB" = 1 ]; then
  echo "ERROR: --deploy 模式禁止使用 --skip-web（必须同步构建并校验 web 静态包）" >&2
  exit 2
fi
if [ "$MODE" = "deploy" ] && [ "$SKIP_REMOTE" = 1 ]; then
  echo "ERROR: --deploy 模式禁止使用 --skip-remote" >&2
  exit 2
fi
if [ "$MODE" = "deploy" ] && [ -n "$OUTPUT_DIR" ]; then
  echo "ERROR: --output-dir 仅支持 --build-only / --dry-run" >&2
  exit 2
fi

validate_git_token() {
  local label=$1 val=$2
  if [ -z "$val" ] || [[ "$val" == -* ]] || [[ "$val" =~ [[:space:][:cntrl:]] ]]; then
    echo "ERROR: 非法 $label 值: $val" >&2
    exit 2
  fi
}
validate_git_token "--remote" "$REMOTE"
validate_git_token "--ref" "$REF"

WT="${WT:-$STATE/worktree}"
BK_ROOT="$PH/backup-fork"

# ---------- 安全闸门 1：严格手动触发（--deploy / --rollback） ----------
enforce_manual_gate() {
  if [ "$MODE" != "deploy" ] && [ "$MODE" != "rollback" ]; then
    return 0
  fi
  if [ "$CONFIRM_MANUAL" != 1 ]; then
    echo "ERROR: 模式 --$MODE 会修改现网服务，拒绝自动或无确认执行。请人工确认后显式传入 --confirm-manual。" >&2
    exit 4
  fi
  if [ -n "${CRON_RUNNING:-}" ] || [ -n "${BOTMUX_AUTO:-}" ] || [ -n "${PERSONA_AUTO_TRIGGER:-}" ]; then
    echo "ERROR: 检测到自动调度环境变量（CRON_RUNNING/BOTMUX_AUTO/PERSONA_AUTO_TRIGGER），拒绝执行 --$MODE。" >&2
    exit 4
  fi
}

# ---------- 安全闸门 2：只允许自有 Fork（Lyinsun/persona），绝不碰 nwverse/persona ----------
is_allowed_fork_url() {
  local url=$1
  local lc
  lc=$(printf '%s' "$url" | tr '[:upper:]' '[:lower:]')
  if [[ "$lc" == *"nwverse/persona"* ]]; then
    return 1
  fi
  if [[ "$url" =~ ^https://github\.com/[Ll]yinsun/persona(\.git)?$ ]] || \
     [[ "$url" =~ ^git@github\.com:[Ll]yinsun/persona(\.git)?$ ]] || \
     [[ "$url" =~ ^ssh://git@github\.com/[Ll]yinsun/persona(\.git)?$ ]]; then
    return 0
  fi
  return 1
}

validate_fork_remote() {
  if [ ! -d "$REPO" ] || ! git -C "$REPO" rev-parse --git-dir >/dev/null 2>&1; then
    echo "ERROR: Fork 仓库不存在或不是合法 Git 仓库: $REPO" >&2
    exit 3
  fi
  local fetch_url push_url
  fetch_url=$(git -C "$REPO" remote get-url -- "$REMOTE" 2>/dev/null || true)
  push_url=$(git -C "$REPO" remote get-url --push -- "$REMOTE" 2>/dev/null || true)
  if [ -z "$fetch_url" ]; then
    echo "ERROR: 仓库 $REPO 未配置远端 $REMOTE" >&2
    exit 3
  fi
  if ! is_allowed_fork_url "$fetch_url"; then
    echo "ERROR: Fail-Closed 拒跑：远端 $REMOTE fetch URL ($fetch_url) 不是合法自有 Fork（Lyinsun/persona）" >&2
    exit 3
  fi
  if [ -n "$push_url" ] && ! is_allowed_fork_url "$push_url"; then
    echo "ERROR: Fail-Closed 拒跑：远端 $REMOTE push URL ($push_url) 不是合法自有 Fork（Lyinsun/persona）" >&2
    exit 3
  fi
}

enforce_manual_gate
if [ "$MODE" != "rollback" ]; then
  validate_fork_remote
fi
if [ "$MODE" != "build-only" ] && [ "${#MACHINES[@]}" -eq 0 ]; then
  echo "ERROR: --$MODE 模式必须显式指定验活节点列表（--machines \"<local_id> <remote_id>\" 或环境变量 PERSONA_MACHINES）" >&2
  exit 2
fi

# ---------- 日志与双层排他锁（R2-04：worktree 锁跨模式互斥 + 部署目标锁按目标路径绑定） ----------
mkdir -p "$STATE"
LOG_FILE="$STATE/deploy.log"
RESULT=()
POST_WARNINGS=()

LOCK_ROOT="/tmp/persona-fork-locks-$(id -u)"
mkdir -p "$LOCK_ROOT"
chmod 700 "$LOCK_ROOT"

path_key() {
  python3 - "$1" <<'PY'
import hashlib, os, sys
p = os.path.realpath(sys.argv[1])
print(hashlib.sha256(p.encode("utf-8")).hexdigest()[:16])
PY
}

# 1) 所有触及编译 worktree 的模式（build-only / dry-run / deploy）共享同一把 worktree 锁
if [ "$MODE" != "rollback" ]; then
  WT_LOCK="$LOCK_ROOT/worktree-$(path_key "$WT").lock"
  exec 8>"$WT_LOCK"
  if ! flock -n 8; then
    echo "ERROR: 已有另一个任务正在使用同一编译 worktree（$WT，锁：$WT_LOCK），拒绝并发修改" >&2
    exit 1
  fi
fi

# 2) 所有触及部署目标目录的模式（deploy / rollback）共享按目标 PH 路径绑定的排他锁
if [ "$MODE" = "deploy" ] || [ "$MODE" = "rollback" ]; then
  TARGET_LOCK="$LOCK_ROOT/target-$(path_key "$PH").lock"
  exec 9>"$TARGET_LOCK"
  if ! flock -n 9; then
    echo "ERROR: 已有另一个 deploy/rollback 任务正在操作目标目录（$PH，锁：$TARGET_LOCK）" >&2
    exit 1
  fi
fi

log() {
  local line
  line="$(date '+%F %T') [$MODE] $*"
  printf '%s\n' "$line" >> "$LOG_FILE" 2>/dev/null || true
  printf '%s\n' "$line" >&2 || true
}

result() {
  RESULT+=("$*")
  log "RESULT: $*"
}

# ---------- 统一状态机与信号处理（R2-11：不可中断区间暂存信号、区间结束恢复处理） ----------
DEPLOY_PHASE="INIT"
RECOVERY_HANDLED=0
BK=""
PRE_RB_BK=""
OWNED_BACKUP_DIR=""
LAST_VALIDATED_DBS=()
LAST_CREATED_DBS=()
RB_MUTATED=0
CUR=""
CUR_HASH=""
CUR_COMMIT=""
WEB_STAGE=0
TERMINATION_REASON=""
PENDING_SIG=""

install_default_signal_traps() {
  trap 'TERMINATION_REASON="收到 HUP 信号"; exit 129' HUP
  trap 'TERMINATION_REASON="收到 INT 信号"; exit 130' INT
  trap 'TERMINATION_REASON="收到 TERM 信号"; exit 143' TERM
}

enter_critical_section() {
  # 嵌套或交接进入保护区时保留已有 PENDING_SIG，绝不清空（R3-03 & R3-05）
  trap 'PENDING_SIG="HUP"' HUP
  trap 'PENDING_SIG="INT"' INT
  trap 'PENDING_SIG="TERM"' TERM
}

sig_to_exit_code() {
  case "${1:-}" in
    HUP)  echo 129 ;;
    INT)  echo 130 ;;
    TERM) echo 143 ;;
    *)    echo 1 ;;
  esac
}

leave_critical_section() {
  local consume=${1:-1}
  install_default_signal_traps
  if [ "$consume" = 1 ] && [ -n "$PENDING_SIG" ]; then
    local sig="$PENDING_SIG"
    PENDING_SIG=""
    TERMINATION_REASON="响应暂存信号 $sig"
    exit "$(sig_to_exit_code "$sig")"
  fi
}

# ---------- 飞书通知（密钥经 stdin/fd 传递，不出现在命令行或日志） ----------
lark_token() {
  [ -r "$LARK_ENV" ] || return 1
  (
    # shellcheck disable=SC1090
    source "$LARK_ENV"
    python3 -c 'import json,os;print(json.dumps({"app_id":os.environ["PERSONAL_LARK_APP_ID"],"app_secret":os.environ["PERSONAL_LARK_APP_SECRET"]}))' |
      "$CURL_BIN" -sS --noproxy '*' -m 20 -X POST "$LARK_API/auth/v3/tenant_access_token/internal" \
        -H 'Content-Type: application/json' --data-binary @- |
      python3 -c 'import json,sys;print(json.load(sys.stdin)["tenant_access_token"])'
  )
}

notify() {
  local text=$1
  if [ "$NOTIFY" != 1 ] || [ "$MODE" = "build-only" ] || [ "$MODE" = "dry-run" ]; then
    log "notify (suppressed): ${text%%$'\n'*}"
    return 0
  fi
  if [ -z "$EMAIL" ]; then
    log "lark: 未配置 PERSONA_NOTIFY_EMAIL（跳过通知）"
    return 0
  fi
  local t
  t=$(lark_token) || { log "lark: 获取 token 失败（跳过通知）"; return 0; }
  python3 -c 'import json,sys;print(json.dumps({"receive_id":sys.argv[1],"msg_type":"text","content":json.dumps({"text":sys.argv[2]},ensure_ascii=False)}))' "$EMAIL" "$text" |
    "$CURL_BIN" -sS --noproxy '*' -m 30 -X POST "$LARK_API/im/v1/messages?receive_id_type=email" \
      -H @<(printf 'Authorization: Bearer %s\n' "$t") \
      -H 'Content-Type: application/json' --data-binary @- |
    python3 -c 'import json,sys;d=json.load(sys.stdin);sys.exit(0 if d.get("code")==0 else 1)' ||
    log "lark: 发送通知失败"
}

fail_pre_cutover() {
  local stage=$1 msg=$2
  result "$stage failed: $msg"
  notify "Persona Fork（devbox1）手动操作在 $stage 阶段失败：$msg。线上未改动。日志：$LOG_FILE"
  exit 1
}

# ---------- HTTP 200 强校验探针（R2-12） ----------
hub_auth_header() {
  python3 - "$PH/hub.json" <<'PY'
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as f:
    tok = json.load(f).get("token", "")
if not tok:
    sys.exit(1)
print("Authorization: Bearer " + tok)
PY
}

# 返回 0 仅当 curl 成功且 HTTP==200，标准输出为响应体
http_get_200() {
  local url=$1 timeout=${2:-5} use_auth=${3:-0}
  local out rc=0 code body
  set +e
  if [ "$use_auth" = 1 ]; then
    out=$("$CURL_BIN" -sS --noproxy '*' -m "$timeout" -H @<(hub_auth_header) -w $'\n%{http_code}' "$url" 2>/dev/null)
    rc=$?
  else
    out=$("$CURL_BIN" -sS --noproxy '*' -m "$timeout" -w $'\n%{http_code}' "$url" 2>/dev/null)
    rc=$?
  fi
  set -e
  [ "$rc" -eq 0 ] || return 1
  code="${out##*$'\n'}"
  [ "$code" = "200" ] || return 1
  body="${out%$'\n'*}"
  printf '%s' "$body"
}

health_version() {
  local timeout=${1:-5} body
  body=$(http_get_200 "$HUB_URL/api/v1/health" "$timeout" 0) || return 1
  python3 -c 'import json,sys;v=json.loads(sys.argv[1]).get("version","");assert isinstance(v,str) and v;print(v)' "$body" 2>/dev/null
}

hub_update_auto() {
  local timeout=${1:-5} body
  body=$(http_get_200 "$HUB_URL/api/v1/hub/update" "$timeout" 1) || { echo "unknown"; return 0; }
  python3 -c 'import json,sys;v=json.loads(sys.argv[1]).get("auto");print("true" if v is True else ("false" if v is False else "unknown"))' "$body" 2>/dev/null || echo "unknown"
}

ext_upgrades_auto() {
  local timeout=${1:-5} body
  body=$(http_get_200 "$HUB_URL/api/v1/extensions/-/upgrades" "$timeout" 1) || { echo "unknown"; return 0; }
  python3 -c 'import json,sys;v=json.loads(sys.argv[1]).get("auto");print("true" if v is True else ("false" if v is False else "unknown"))' "$body" 2>/dev/null || echo "unknown"
}

machines_status() {
  local timeout=${1:-5} body
  body=$(http_get_200 "$HUB_URL/api/v1/machines" "$timeout" 1) || return 1
  python3 - "$body" <<'PY'
import json, sys
d = json.loads(sys.argv[1])
m = d.get("machines", d) if isinstance(d, dict) else d
if not isinstance(m, list):
    sys.exit(1)
for x in m:
    print(x.get("id", ""), str(x.get("online", False)).lower(), x.get("node_version") or "-")
PY
}

pgx() {
  if [ -n "$PGX_BIN" ]; then
    "$PGX_BIN" "$@"
  else
    sudo -n docker exec -i persona-postgres "$@"
  fi
}

# 非流式数据库命令显式隔离标准输入，杜绝 docker exec -i 消费外层循环输入（R3-01）
pgx_nostdin() {
  pgx "$@" </dev/null
}

psql_q() { pgx_nostdin psql -U persona -d "$1" -v ON_ERROR_STOP=1 -Atc "$2"; }
db_list() { psql_q postgres "select datname from pg_database where not datistemplate order by 1"; }

migrations_list() {
  local has
  has=$(psql_q "$1" "select to_regclass('schema_migrations') is not null") || return 1
  if [ "$has" != "t" ]; then
    return 0
  fi
  psql_q "$1" "select version from schema_migrations order by 1"
}

# ---------- 服务三态模型：ACTIVE / STOPPED / UNKNOWN（R2-01） ----------
unit_state() {
  local unit=$1 out rc=0 st
  set +e
  out=$("$SYSTEMCTL_BIN" --user show "$unit" -p ActiveState --value 2>/dev/null)
  rc=$?
  set -e
  if [ "$rc" -ne 0 ] || [ -z "$out" ]; then
    echo "UNKNOWN"
    return 0
  fi
  st=$(head -n 1 <<<"$out" | tr -d '[:space:]')
  case "$st" in
    active|activating|reloading|deactivating) echo "ACTIVE" ;;
    inactive|failed) echo "STOPPED" ;;
    *) echo "UNKNOWN" ;;
  esac
}

STOP_ERR=""
stop_and_confirm_stopped() {
  STOP_ERR=""
  local stop_rc=0 sock_st svc_st
  set +e
  "$SYSTEMCTL_BIN" --user stop personad.socket personad.service
  stop_rc=$?
  set -e
  sock_st=$(unit_state personad.socket)
  svc_st=$(unit_state personad.service)
  if [ "$stop_rc" -eq 0 ] && [ "$sock_st" = "STOPPED" ] && [ "$svc_st" = "STOPPED" ]; then
    return 0
  fi
  STOP_ERR="stop_rc=$stop_rc socket=$sock_st service=$svc_st"
  return 1
}

# ---------- 严格毫秒级单调截止时间验证（R2-09 & R2-12） ----------
monotonic_ms() {
  python3 -c 'import time; print(int(time.monotonic() * 1000))'
}

machine_status_line() {
  local want_id=$1 table=$2 _rid _rest
  while IFS=' ' read -r _rid _rest; do
    if [ "$_rid" = "$want_id" ]; then
      printf '%s %s\n' "$_rid" "$_rest"
      return 0
    fi
  done <<<"$table"
  return 1
}

VERIFY_ERR=""
verify_live() {
  local want=$1
  local now_ms deadline_ms rem_ms req_s v page m id line bad=""
  now_ms=$(monotonic_ms)
  deadline_ms=$((now_ms + VERIFY_TIMEOUT * 1000))

  while true; do
    now_ms=$(monotonic_ms)
    rem_ms=$((deadline_ms - now_ms))
    if [ "$rem_ms" -le 0 ]; then
      break
    fi
    req_s=$(( (rem_ms + 999) / 1000 ))
    [ "$req_s" -gt 5 ] && req_s=5

    if ! v=$(health_version "$req_s"); then
      bad="health HTTP 非 200 或不可达"
    elif [ "$v" != "$want" ]; then
      bad="health 版本=${v}（期望 $want）"
    else
      now_ms=$(monotonic_ms); rem_ms=$((deadline_ms - now_ms))
      [ "$rem_ms" -le 0 ] && { bad="验证超时（总上限 ${VERIFY_TIMEOUT}s）"; break; }
      req_s=$(( (rem_ms + 999) / 1000 )); [ "$req_s" -gt 5 ] && req_s=5
      page=$("$CURL_BIN" -sS --noproxy '*' -m "$req_s" -o /dev/null -w '%{http_code}' "$HUB_URL/" 2>/dev/null || echo "000")
      if [ "$page" != "200" ]; then
        bad="首页 HTTP=$page"
      else
        now_ms=$(monotonic_ms); rem_ms=$((deadline_ms - now_ms))
        [ "$rem_ms" -le 0 ] && { bad="验证超时（总上限 ${VERIFY_TIMEOUT}s）"; break; }
        req_s=$(( (rem_ms + 999) / 1000 )); [ "$req_s" -gt 5 ] && req_s=5
        if ! m=$(machines_status "$req_s"); then
          bad="machines 接口 HTTP 非 200 或不可达"
        else
          bad=""
          for id in "${MACHINES[@]}"; do
            line=$(machine_status_line "$id" "$m" || true)
            if [ "$line" != "$id true $want" ]; then
              bad+="${id}(${line:-不在列表}) "
            fi
          done
          if [ -z "$bad" ]; then
            # 最终返回成功前强制复核截止时间（R2-09）
            now_ms=$(monotonic_ms)
            if [ "$now_ms" -le "$deadline_ms" ]; then
              return 0
            fi
            bad="验证完成但已超出 ${VERIFY_TIMEOUT}s 硬上限"
            break
          fi
        fi
      fi
    fi

    now_ms=$(monotonic_ms)
    rem_ms=$((deadline_ms - now_ms))
    [ "$rem_ms" -le 0 ] && break
    local nap_s="$VERIFY_INTERVAL"
    local rem_s=$(( rem_ms / 1000 ))
    if [ "$rem_s" -le 0 ]; then
      sleep 0.2
    else
      [ "$nap_s" -gt "$rem_s" ] && nap_s="$rem_s"
      sleep "$nap_s"
    fi
  done

  VERIFY_ERR="${bad:-验证超时（上限 ${VERIFY_TIMEOUT}s）}"
  log "verify_live failed: $VERIFY_ERR"
  return 1
}

# ---------- 三位一体快照契约：创建、验证与恢复严格一致（R2-03 & R3-04 & R3-06） ----------
# 参数：bk [require_complete=1]
validate_backup_dir() {
  local bk=$1 require_complete=${2:-1}
  if [ ! -d "$bk" ]; then
    echo "ERROR: 备份目录不存在: $bk" >&2
    return 1
  fi
  local req
  if [ "$require_complete" = 1 ] && [ ! -f "$bk/COMPLETE" ]; then
    echo "ERROR: 备份快照不完整，缺少必需文件: $bk/COMPLETE" >&2
    return 1
  fi
  for req in MANIFEST.json SHA256SUMS version commit databases dbs_backed personad personad.devbox2 home.tgz web.tgz; do
    if [ ! -f "$bk/$req" ]; then
      echo "ERROR: 备份快照不完整，缺少必需文件: $bk/$req" >&2
      return 1
    fi
  done

  local validated_dbs_out=""
  if ! validated_dbs_out=$(python3 - "$bk" <<'PY'
import hashlib, json, pathlib, re, sys
bk = pathlib.Path(sys.argv[1])
m = json.loads((bk / "MANIFEST.json").read_text(encoding="utf-8"))
if m.get("format_version") != 1:
    sys.exit("unsupported backup format_version")
if m.get("has_web") is not True:
    sys.exit("MANIFEST.json requires has_web=true")

dbs_raw = (bk / "dbs_backed").read_bytes()
dbs_file = [x.strip() for x in dbs_raw.decode("utf-8").splitlines() if x.strip()]
all_dbs = [x.strip() for x in (bk / "databases").read_text(encoding="utf-8").splitlines() if x.strip()]
manifest_dbs = m.get("backed_dbs") or []

if set(dbs_file) != set(manifest_dbs) or len(dbs_file) != len(manifest_dbs):
    sys.exit(f"dbs_backed ({dbs_file}) != MANIFEST backed_dbs ({manifest_dbs})")
if "persona" not in dbs_file:
    sys.exit("core database 'persona' missing from backed databases")
for db in dbs_file:
    if not re.fullmatch(r"[a-zA-Z0-9_]+", db):
        sys.exit(f"invalid db name: {db}")
    if db not in all_dbs:
        sys.exit(f"backed db {db} not present in databases list")

comps = m.get("components") or []
expected_comps = {"version", "commit", "databases", "dbs_backed", "personad", "personad.devbox2", "home.tgz", "web.tgz"}
for db in dbs_file:
    expected_comps.update({f"{db}.dump", f"{db}.props", f"{db}.migrations"})
if set(comps) != expected_comps:
    sys.exit(f"MANIFEST components mismatch: got={sorted(comps)} expected={sorted(expected_comps)}")
for c in comps:
    if "/" in c or ".." in c or not (bk / c).is_file():
        sys.exit(f"missing or unsafe backup component: {c}")

# R3-04 & R8-01：逐行强核验 64 位 SHA256 摘要，并针对同一次读取的 dbs_raw 直接校验其摘要，消除二次磁盘重读窗口
sum_map = {}
for raw_line in (bk / "SHA256SUMS").read_text(encoding="utf-8").splitlines():
    if not raw_line:
        sys.exit("empty line in SHA256SUMS")
    m_line = re.fullmatch(r"([0-9a-fA-F]{64}) [ *]([^\s/]+)", raw_line)
    if not m_line:
        sys.exit(f"malformed SHA256SUMS entry: {raw_line}")
    digest, fname = m_line.group(1).lower(), m_line.group(2)
    if ".." in fname or fname in sum_map:
        sys.exit(f"unsafe or duplicate filename in SHA256SUMS: {fname}")
    sum_map[fname] = digest

expected_sum_files = expected_comps | {"MANIFEST.json"}
if set(sum_map.keys()) != expected_sum_files:
    sys.exit(f"SHA256SUMS entries mismatch: got={sorted(sum_map.keys())} expected={sorted(expected_sum_files)}")

if hashlib.sha256(dbs_raw).hexdigest() != sum_map["dbs_backed"]:
    sys.exit("dbs_backed digest mismatch against SHA256SUMS")

print("\n".join(dbs_file))
PY
  ); then
    echo "ERROR: 备份 MANIFEST.json / 清单 / SHA256SUMS 格式或覆盖校验失败: $bk" >&2
    return 1
  fi

  # R3-04：使用 --strict 校验所有文件完整摘要
  if ! ( cd "$bk" && sha256sum --strict -c SHA256SUMS >/dev/null 2>&1 ); then
    echo "ERROR: 备份目录 SHA256SUMS --strict 内容校验失败（文件损坏、格式异常或被篡改）: $bk" >&2
    return 1
  fi

  tar -tzf "$bk/home.tgz" >/dev/null || { echo "ERROR: 无法读取 $bk/home.tgz" >&2; return 1; }
  tar -tzf "$bk/web.tgz" >/dev/null || { echo "ERROR: 无法读取 $bk/web.tgz" >&2; return 1; }

  # R8-01：直接使用 Python 原子校验并核对过 SHA256 的内存库集合，绝不再次重读磁盘 dbs_backed
  local val_dbs=() db
  mapfile -t val_dbs <<<"$validated_dbs_out"
  if [ "${#val_dbs[@]}" -eq 0 ] || ! grep -qx "persona" <<<"$validated_dbs_out"; then
    echo "ERROR: 校验导出的数据库集合无效（为空或缺少核心库 persona）" >&2
    return 1
  fi
  for db in "${val_dbs[@]}"; do
    [ -n "$db" ] || continue
    pgx pg_restore -l < "$bk/$db.dump" >/dev/null || {
      echo "ERROR: pg_restore -l 无法读取 $bk/$db.dump" >&2
      return 1
    }
  done

  LAST_VALIDATED_DBS=("${val_dbs[@]}")
  return 0
}

create_backup_snapshot() {
  local bk=$1 ver=$2 commit_sha=${3:-unknown}
  # R4-03 & R5-01：排他创建全新快照目录，仅在本次排他创建成功后登记归属标记 OWNED_BACKUP_DIR
  mkdir -p "$(dirname "$bk")" || return 1
  if ! mkdir "$bk" 2>/dev/null; then
    log "backup error: 快照目录已存在，拒绝原地覆盖: $bk"
    return 1
  fi
  OWNED_BACKUP_DIR="$bk"
  chmod 700 "$bk" || return 1
  printf '%s\n' "$ver" > "$bk/version" || return 1
  printf '%s\n' "$commit_sha" > "$bk/commit" || return 1

  local dbs_before
  dbs_before=$(db_list) || return 1
  printf '%s\n' "$dbs_before" > "$bk/databases" || return 1
  : > "$bk/dbs_backed" || return 1

  local db backed=()
  for db in "${DBS[@]}"; do
    if grep -qx "$db" "$bk/databases"; then
      psql_q postgres "select pg_encoding_to_char(encoding)||'|'||datcollate||'|'||datctype from pg_database where datname='$db'" > "$bk/$db.props" || return 1
      pgx pg_dump -U persona -Fc "$db" > "$bk/$db.dump" || return 1
      [ -s "$bk/$db.dump" ] || return 1
      pgx pg_restore -l < "$bk/$db.dump" >/dev/null || return 1
      migrations_list "$db" > "$bk/$db.migrations" || return 1
      printf '%s\n' "$db" >> "$bk/dbs_backed" || return 1
      backed+=("$db")
    fi
  done
  if [ "${#backed[@]}" -eq 0 ] || ! grep -qx "persona" "$bk/dbs_backed"; then
    log "backup error: 核心业务库 persona 未备份成功（backed=${backed[*]:-none}）"
    return 1
  fi

  cp -p "$PH/bin/personad" "$bk/personad" || return 1

  # 强制要求现网 web 目录存在并完整打包为 web.tgz（R2-03）
  if [ ! -d "$PH/web" ]; then
    log "backup error: 现网目录 $PH/web 不存在，无法建立完整快照"
    return 1
  fi
  tar -C "$PH/web" -czf "$bk/web.tgz" . || return 1
  tar -tzf "$bk/web.tgz" >/dev/null || return 1

  local tar_rc=0
  set +e
  tar -C "$PH" -czf "$bk/home.tgz" --exclude=./bin --exclude='./web' --exclude='./web.*' --exclude='./backup-*' \
    --exclude='*.sock' --exclude=./run .
  tar_rc=$?
  set -e
  if [ "$tar_rc" -gt 1 ] || ! tar -tzf "$bk/home.tgz" >/dev/null; then
    rm -f "$bk/home.tgz"
    return 1
  fi

  "${SSH[@]}" "$D2" 'cd ~/.persona-hub/bin && cp -p personad personad.prev' || return 1
  "${SCP[@]}" "$D2:.persona-hub/bin/personad.prev" "$bk/personad.devbox2" || return 1
  [ -s "$bk/personad.devbox2" ] || return 1

  local components=(version commit databases dbs_backed personad personad.devbox2 home.tgz web.tgz)
  for db in "${backed[@]}"; do
    components+=("$db.dump" "$db.props" "$db.migrations")
  done

  python3 - "$bk/MANIFEST.json" "$ver" "$commit_sha" "${backed[*]}" "${components[*]}" <<'PY'
import datetime, json, pathlib, sys
manifest = {
    "format_version": 1,
    "created_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    "version": sys.argv[2],
    "commit": sys.argv[3],
    "has_web": True,
    "backed_dbs": [x for x in sys.argv[4].split() if x],
    "components": [x for x in sys.argv[5].split() if x],
    "sha256sums_file": "SHA256SUMS",
}
pathlib.Path(sys.argv[1]).write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
PY

  ( cd "$bk" && sha256sum "${components[@]}" MANIFEST.json > SHA256SUMS ) || return 1

  # R3-06：先自验除 COMPLETE 外全部组件，通过后再原子发布 COMPLETE 标记，并直接导出内存备份集合（R7-01）
  validate_backup_dir "$bk" 0 || return 1
  date -u '+%Y-%m-%dT%H:%M:%SZ' > "$bk/COMPLETE.tmp" || return 1
  mv -f "$bk/COMPLETE.tmp" "$bk/COMPLETE" || return 1
  LAST_CREATED_DBS=("${backed[@]}")
  return 0
}

# ---------- 统一回滚引擎（调用方负责包裹关键保护区，R3-01/R3-03/R6-01/R7-01/R7-02） ----------
# 参数：bk reason restore_web rename_unknown_dbs expected_dbs_space_sep（第 5 参数强制非空且必含 persona）
RB_ERR=()
rollback_from_dir() {
  local bk=$1 why=$2 restore_web=${3:-1} rename_unknown_dbs=${4:-0} expected_dbs_str=${5:-}
  log "rollback_from_dir: bk=$bk reason=$why restore_web=$restore_web rename_unknown=$rename_unknown_dbs"
  RB_ERR=()
  RB_MUTATED=0

  # R7-01：独立可信内存基准强制非空且必含核心库 persona（Fail-Closed，绝不跳过第二层校验）
  local exp_arr=()
  if [ -n "$expected_dbs_str" ]; then
    read -r -a exp_arr <<<"$expected_dbs_str"
  fi
  local exp_has_persona=0 _d
  for _d in "${exp_arr[@]}"; do
    [ "$_d" = "persona" ] && { exp_has_persona=1; break; }
  done
  if [ "${#exp_arr[@]}" -eq 0 ] || [ "$exp_has_persona" -ne 1 ]; then
    RB_ERR+=("缺少有效的独立可信恢复库基准（为空或缺少核心库 persona），未改动文件与数据库")
    return 1
  fi

  # R4-01 & R6-01：动任何文件或数据库前，重跑全量快照校验（含 SHA256SUMS --strict 与 MANIFEST 交叉检查）
  if ! validate_backup_dir "$bk" 1 >/dev/null 2>&1; then
    RB_ERR+=("恢复前快照完整性复检失败（$bk 可能损坏或被部分截断），未改动文件与数据库")
    return 1
  fi

  local rb_dbs=("${LAST_VALIDATED_DBS[@]}")
  local rb_has_persona=0
  for _d in "${rb_dbs[@]}"; do
    [ "$_d" = "persona" ] && { rb_has_persona=1; break; }
  done
  if [ "${#rb_dbs[@]}" -eq 0 ] || [ "$rb_has_persona" -ne 1 ]; then
    RB_ERR+=("无法读取有效恢复清单 $bk/dbs_backed（为空或缺少核心库 persona），未改动文件与数据库")
    return 1
  fi

  if [ "${#rb_dbs[@]}" -ne "${#exp_arr[@]}" ] || \
     [ "$(printf '%s\n' "${rb_dbs[@]}" | sort)" != "$(printf '%s\n' "${exp_arr[@]}" | sort)" ]; then
    RB_ERR+=("快照清单(${rb_dbs[*]})与独立可信基准(${exp_arr[*]})不一致，未改动文件与数据库")
    return 1
  fi

  if ! stop_and_confirm_stopped; then
    RB_ERR+=("无法确认停服（$STOP_ERR），未改动文件与数据库")
    return 1
  fi

  # 从此处起进入实际文件与数据库写入阶段（R7-02）
  RB_MUTATED=1

  if [ ! -f "$bk/personad.devbox2" ]; then
    RB_ERR+=("快照缺少 personad.devbox2")
  elif "${SCP[@]}" "$bk/personad.devbox2" "$D2:.persona-hub/bin/personad.rb.tmp" && \
       "${SSH[@]}" "$D2" 'chmod 755 ~/.persona-hub/bin/personad.rb.tmp && mv -f ~/.persona-hub/bin/personad.rb.tmp ~/.persona-hub/bin/personad'; then
    log "rollback: devbox2 personad restored from snapshot"
  else
    RB_ERR+=("devbox2 二进制未换回")
  fi

  if cp -p "$bk/personad" "$PH/bin/personad.rb.tmp" && mv -f "$PH/bin/personad.rb.tmp" "$PH/bin/personad"; then
    log "rollback: devbox1 personad restored"
  else
    RB_ERR+=("devbox1 二进制未换回")
  fi

  if [ "$restore_web" = 1 ]; then
    rm -rf -- "$PH/web.failed" "$PH/web.rb.tmp"
    if [ -f "$bk/web.tgz" ]; then
      if mkdir -p "$PH/web.rb.tmp" && tar -xzf "$bk/web.tgz" -C "$PH/web.rb.tmp" && chmod 755 "$PH/web.rb.tmp"; then
        if { [ ! -d "$PH/web" ] || mv "$PH/web" "$PH/web.failed"; } && mv "$PH/web.rb.tmp" "$PH/web"; then
          log "rollback: web restored from snapshot web.tgz"
        else
          RB_ERR+=("网页替换失败")
        fi
      else
        RB_ERR+=("解压快照 web.tgz 失败")
      fi
    else
      RB_ERR+=("快照缺少 web.tgz，无法恢复网页")
    fi
  fi

  rm -rf -- "$bk/managers.failed"
  if { [ ! -d "$PH/managers" ] || mv "$PH/managers" "$bk/managers.failed"; } && tar -xzf "$bk/home.tgz" -C "$PH"; then
    log "rollback: home.tgz restored"
  else
    RB_ERR+=("数据目录未恢复")
  fi

  # R3-01 & R4-01：使用已预校验的 rb_dbs + pgx_nostdin，杜绝 docker exec -i 吞掉后续库名；严格核对恢复集合
  local restored_dbs=() db props enc coll ctype rb_ts rc got_mig want_mig
  rb_ts=$(date +%Y%m%d_%H%M%S)
  for db in "${rb_dbs[@]}"; do
    [ -n "$db" ] || continue
    if ! [[ "$db" =~ ^[a-zA-Z0-9_]+$ ]]; then
      RB_ERR+=("非法库名 $db")
      continue
    fi
    props=$(cat "$bk/$db.props")
    IFS='|' read -r enc coll ctype <<<"$props"
    if pgx_nostdin dropdb -U persona --force --if-exists "$db" && \
       pgx_nostdin createdb -U persona -O persona -T template0 -E "$enc" --lc-collate="$coll" --lc-ctype="$ctype" "$db"; then
      rc=0
      set +e
      pgx pg_restore -U persona -d "$db" --no-owner --exit-on-error < "$bk/$db.dump"
      rc=$?
      set -e
      if [ "$rc" -ne 0 ]; then
        RB_ERR+=("$db pg_restore 失败 (rc=$rc)")
        continue
      fi
      if ! got_mig=$(migrations_list "$db"); then
        RB_ERR+=("$db 恢复后无法读取 schema_migrations")
        continue
      fi
      want_mig=$(cat "$bk/$db.migrations")
      if [ "$got_mig" != "$want_mig" ]; then
        RB_ERR+=("$db 恢复后迁移记录与备份不一致")
        continue
      fi
      restored_dbs+=("$db")
    else
      RB_ERR+=("$db 重建失败")
    fi
  done

  if [ "${#restored_dbs[@]}" -ne "${#rb_dbs[@]}" ] || \
     [ "$(printf '%s\n' "${restored_dbs[@]}" | sort)" != "$(printf '%s\n' "${rb_dbs[@]}" | sort)" ]; then
    RB_ERR+=("实际恢复数据库集合(${restored_dbs[*]:-none})与快照清单(${rb_dbs[*]:-none})不一致")
  fi

  local all unknown_dbs=()
  if all=$(db_list); then
    mapfile -t unknown_dbs < <(grep -vxFf "$bk/databases" <<<"$all" || true)
    for db in "${unknown_dbs[@]}"; do
      [ -n "$db" ] || continue
      if [ "$rename_unknown_dbs" = 1 ]; then
        if ! [[ "$db" =~ ^[a-zA-Z0-9_]+$ ]]; then
          RB_ERR+=("跳过非法新库名 $db")
          continue
        fi
        psql_q postgres "alter database \"$db\" rename to \"${db}_failed_${rb_ts}\"" || RB_ERR+=("新库 $db 改名失败")
      else
        log "rollback notice: 检测到快照外数据库 '$db'（手工历史回滚默认保留，不自动改名）"
      fi
    done
  else
    RB_ERR+=("查不到数据库列表，无法核对新增数据库")
  fi

  if [ "${#RB_ERR[@]}" -ne 0 ]; then
    log "rollback incomplete: ${RB_ERR[*]}"
    return 1
  fi

  "$SYSTEMCTL_BIN" --user reset-failed personad.service personad.socket 2>/dev/null || true
  if ! "$SYSTEMCTL_BIN" --user start personad.socket personad.service; then
    RB_ERR+=("回滚后 start 失败")
    return 1
  fi
  return 0
}

# 终态失败强制停服并给出与真实服务状态严格一致的描述（R2-02）
FINAL_SVC_NOTE=""
enforce_stopped_on_failure() {
  if stop_and_confirm_stopped; then
    FINAL_SVC_NOTE="服务已确认停止"
  else
    FINAL_SVC_NOTE="服务状态未知或仍在运行（$STOP_ERR），需立即人工核验"
  fi
}

recover_stopped_backup() {
  local why=$1
  [ "$RECOVERY_HANDLED" = 1 ] && return 0
  RECOVERY_HANDLED=1
  enter_critical_section
  log "recover_stopped_backup: $why"
  # R5-01：仅清理本次排他创建的未完成目录，绝不删除非本次创建的既有同名目录
  if [ -n "$BK" ] && [ "$OWNED_BACKUP_DIR" = "$BK" ] && [ ! -f "$BK/COMPLETE" ] && [[ "$BK" == "$BK_ROOT/"* ]]; then
    rm -rf -- "$BK" 2>/dev/null || true
  fi
  "$SYSTEMCTL_BIN" --user reset-failed personad.service personad.socket 2>/dev/null || true
  if "$SYSTEMCTL_BIN" --user start personad.socket personad.service && verify_live "$CUR"; then
    result "backup failed: $why（旧服务 $CUR 已重新启动，线上未改动）"
    notify "Persona Fork（devbox1）在备份阶段失败：$why。已重启旧服务 $CUR，线上未改动。日志：$LOG_FILE"
  else
    enforce_stopped_on_failure
    result "backup failed: $why；旧服务重启或验活失败（${VERIFY_ERR:-systemctl start 失败}；$FINAL_SVC_NOTE）"
    notify "Persona Fork（devbox1）备份阶段失败且旧服务恢复未通过（$FINAL_SVC_NOTE），请人工介入：$why；${VERIFY_ERR:-systemctl start 失败}。日志：$LOG_FILE"
  fi
  leave_critical_section 0
}

# R3-03：将恢复、验活、终态停服与结果登记整体纳入不可中断保护区
recover_deploy_rollback() {
  local why=$1
  [ "$RECOVERY_HANDLED" = 1 ] && return 0
  RECOVERY_HANDLED=1
  enter_critical_section
  local restore_web=0
  [ "$WEB_STAGE" -ge 1 ] && restore_web=1
  if rollback_from_dir "$BK" "$why" "$restore_web" 1 "${BACKED[*]:-}" && verify_live "$CUR"; then
    result "hub rolled_back: $why -> 已恢复到 $CUR"
    notify "Persona Fork（devbox1）手工部署失败并已回滚：$why。已恢复到 $CUR，校验通过。备份：$BK"
  else
    local err_detail="${RB_ERR[*]:-回滚后健康检查不通过（$VERIFY_ERR）}"
    enforce_stopped_on_failure
    result "hub failed: $why；回滚失败（$FINAL_SVC_NOTE）：$err_detail"
    notify "Persona Fork（devbox1）部署失败且回滚未通过（$FINAL_SVC_NOTE），请人工介入：$why；$err_detail。备份：$BK；日志：$LOG_FILE"
  fi
  leave_critical_section 0
}

recover_manual_rollback_failure() {
  local why=$1
  [ "$RECOVERY_HANDLED" = 1 ] && return 0
  RECOVERY_HANDLED=1
  enter_critical_section
  log "recover_manual_rollback_failure: $why (mutated=$RB_MUTATED pre_rb_bk=${PRE_RB_BK:-none})"
  # R7-02：若目标恢复在动任何文件或数据库前即被拒绝（RB_MUTATED=0），直接重启原服务，不做破坏性数据库重建
  if [ "$RB_MUTATED" = 0 ] && [ -n "$CUR" ]; then
    log "target rollback rejected before any mutation; restarting original service $CUR without DB rebuild"
    "$SYSTEMCTL_BIN" --user reset-failed personad.service personad.socket 2>/dev/null || true
    if "$SYSTEMCTL_BIN" --user start personad.socket personad.service && verify_live "$CUR"; then
      result "rollback rejected pre-mutation ($why); restarted original service $CUR (0 DB rebuild)"
      notify "Persona Fork（devbox1）手工回滚在写入前被拒绝（$why），已直接重启原服务 $CUR，未重建数据库。恢复点留存：$PRE_RB_BK"
      leave_critical_section 0
      return 0
    fi
    local restart_err="${VERIFY_ERR:-systemctl start 失败}"
    enforce_stopped_on_failure
    result "rollback rejected pre-mutation ($why); original service restart failed ($FINAL_SVC_NOTE): $restart_err"
    notify "Persona Fork（devbox1）手工回滚写入前被拒绝且重启原服务失败（$FINAL_SVC_NOTE），请人工介入：$why；$restart_err。日志：$LOG_FILE"
    leave_critical_section 0
    return 1
  fi

  if [ -n "$PRE_RB_BK" ] && [ -f "$PRE_RB_BK/COMPLETE" ] && [ -n "$CUR" ]; then
    log "attempting recovery to pre-rollback snapshot $PRE_RB_BK ($CUR)"
    if rollback_from_dir "$PRE_RB_BK" "recover pre-rollback after: $why" 1 0 "${PRE_RB_BACKED[*]:-}" && verify_live "$CUR"; then
      result "rollback failed ($why); recovered to pre-rollback state $CUR ($PRE_RB_BK)"
      notify "Persona Fork（devbox1）手工回滚失败（$why），已自动恢复至回滚前状态 $CUR。恢复点：$PRE_RB_BK"
      leave_critical_section 0
      return 0
    fi
  fi
  local err_detail="${RB_ERR[*]:-$VERIFY_ERR}"
  enforce_stopped_on_failure
  result "rollback failed ($why); pre-rollback recovery incomplete ($FINAL_SVC_NOTE): $err_detail"
  notify "Persona Fork（devbox1）手工回滚失败且恢复点回退未通过（$FINAL_SVC_NOTE），请人工介入：$why；$err_detail。回滚前恢复点：${PRE_RB_BK:-无}；日志：$LOG_FILE"
  leave_critical_section 0
}

on_exit() {
  local rc=$?
  if [ "$rc" -ne 0 ] && [ "$RECOVERY_HANDLED" = 0 ]; then
    local reason="${TERMINATION_REASON:-意外退出 rc=$rc}"
    case "$DEPLOY_PHASE" in
      STOPPED_FOR_BACKUP)
        recover_stopped_backup "$reason"
        ;;
      BACKED_UP|SWITCHING)
        recover_deploy_rollback "$reason"
        ;;
      ROLLBACK_PREPARING)
        if [ -n "$PRE_RB_BK" ] && [ "$OWNED_BACKUP_DIR" = "$PRE_RB_BK" ] && [ ! -f "$PRE_RB_BK/COMPLETE" ] && [[ "$PRE_RB_BK" == "$BK_ROOT/"* ]]; then
          rm -rf -- "$PRE_RB_BK" 2>/dev/null || true
        fi
        if [ -n "$CUR" ]; then
          BK=""
          recover_stopped_backup "回滚前建立恢复点阶段中断: $reason"
        fi
        ;;
      ROLLBACK_SWITCHING)
        recover_manual_rollback_failure "$reason"
        ;;
    esac
  fi

  # R3-05：若保护区期间收到暂存信号，在全部恢复与终态登记完成后统一以信号退出码收尾
  if [ -n "$PENDING_SIG" ]; then
    rc=$(sig_to_exit_code "$PENDING_SIG")
    PENDING_SIG=""
  fi

  {
    echo "persona-fork-deploy $(date '+%F %T') mode=$MODE phase=$DEPLOY_PHASE exit=$rc"
    if [ "${#RESULT[@]}" -gt 0 ]; then
      printf '%s\n' "${RESULT[@]}"
    fi
    if [ "${#POST_WARNINGS[@]}" -gt 0 ]; then
      printf 'WARN: %s\n' "${POST_WARNINGS[@]}"
    fi
    echo "log: $LOG_FILE"
  } > "$STATE/last-result.txt" 2>/dev/null || true

  # 若因暂存信号更新了最终退出码，显式以该退出码退出
  trap - EXIT
  exit "$rc"
}

trap on_exit EXIT
install_default_signal_traps

# ==============================================================================
# 模式分支 A：独立一键手工回滚 --rollback <backup_dir> --confirm-manual
# ==============================================================================
if [ "$MODE" = "rollback" ]; then
  log "=== start manual rollback from $ROLLBACK_DIR ==="
  # 停服前区分现网运行态与已停服应急态：仅当 personad.service 与 personad.socket 均确为 STOPPED 时允许应急回滚直接沿用显式名单；否则必须通过 HTTP 200 精确字符串校验全部显式节点 ID 已注册
  local_rb_svc=$(unit_state "personad.service")
  local_rb_sock=$(unit_state "personad.socket")
  if [ "$local_rb_svc" = "STOPPED" ] && [ "$local_rb_sock" = "STOPPED" ]; then
    log "rollback pre-check: personad.service and personad.socket are both STOPPED (emergency rollback); using explicit MACHINES=${MACHINES[*]}"
  else
    local_rb_m=""
    if ! local_rb_m=$(machines_status 5); then
      fail_pre_cutover rollback "单元当前状态 service=$local_rb_svc socket=$local_rb_sock，无法通过 HTTP 200 读取 /api/v1/machines 校验显式节点列表（停服前已拒绝，线上未改动）"
    fi
    for _mid in "${MACHINES[@]}"; do
      if ! machine_status_line "$_mid" "$local_rb_m" >/dev/null; then
        fail_pre_cutover rollback "指定的节点 ID $_mid 不在现网 /api/v1/machines 注册列表中（停服前已拒绝，线上未改动）"
      fi
    done
  fi
  validate_backup_dir "$ROLLBACK_DIR" || fail_pre_cutover rollback "备份快照完整性校验失败（停服前已拒绝，线上未改动）"
  db_list >/dev/null || fail_pre_cutover rollback "连不上数据库（persona-postgres）"
  "${SSH[@]}" "$D2" true || fail_pre_cutover rollback "ssh $D2 不通"
  [ "$(df -Pk "$PH" | awk 'NR==2{print $4}')" -gt "$MIN_FREE_KB" ] || fail_pre_cutover rollback "$PH 磁盘剩余不足以建立回滚前恢复点"

  TARGET_VER=$(tr -d '[:space:]' < "$ROLLBACK_DIR/version")
  [ -n "$TARGET_VER" ] || fail_pre_cutover rollback "备份目录 version 文件为空"
  # R7-01：直接继承 validate_backup_dir 刚确认的内存集合，绝不再重读磁盘
  TARGET_BACKED=("${LAST_VALIDATED_DBS[@]}")
  PRE_RB_BACKED=()
  CUR=$(health_version 5 || true)
  if [ -z "$CUR" ]; then
    CUR=$("$PH/bin/personad" --version 2>/dev/null | head -n 1 || echo "unknown")
  fi

  # R3-02：将初次停服与恢复阶段登记纳入同一保护区，消除中断窗口
  TS_RB=$(date +%Y%m%d-%H%M%S)
  PRE_RB_BK="$BK_ROOT/pre-rollback-${PERSONA_TEST_PRE_RB_SUFFIX:-${TS_RB}-$$}"
  enter_critical_section
  if ! stop_and_confirm_stopped; then
    leave_critical_section 0
    fail_pre_cutover rollback "无法确认服务已停止（$STOP_ERR），已中止且未改动任何文件或数据库"
  fi
  DEPLOY_PHASE="ROLLBACK_PREPARING"
  leave_critical_section 1

  if ! create_backup_snapshot "$PRE_RB_BK" "$CUR" "pre-rollback"; then
    TERMINATION_REASON="建立回滚前恢复点 $PRE_RB_BK 失败"
    exit 1
  fi
  PRE_RB_BACKED=("${LAST_CREATED_DBS[@]}")
  log "pre-rollback recovery snapshot ready: $PRE_RB_BK ($CUR dbs=${PRE_RB_BACKED[*]})"

  # R3-03：整个目标恢复 + 验活 + 失败时向 pre-rollback 恢复点交接全程处于同一连续保护区，绝不中途解除保护
  DEPLOY_PHASE="ROLLBACK_SWITCHING"
  enter_critical_section
  if rollback_from_dir "$ROLLBACK_DIR" "manual rollback to $TARGET_VER" 1 0 "${TARGET_BACKED[*]}" && verify_live "$TARGET_VER"; then
    DEPLOY_PHASE="ROLLBACK_DONE"
    result "rollback ok -> $TARGET_VER (from $ROLLBACK_DIR; pre_rollback_snapshot=$PRE_RB_BK)"
    notify "Persona Fork（devbox1）手工回滚成功：已恢复到 $TARGET_VER。备份源：$ROLLBACK_DIR；回滚前恢复点：$PRE_RB_BK"
    leave_critical_section 1
    exit 0
  else
    # 保持保护区不解除，直接交接至 recover_manual_rollback_failure（交接窗口归零）
    recover_manual_rollback_failure "恢复到 $TARGET_VER 失败（${RB_ERR[*]:-$VERIFY_ERR}）"
    exit 1
  fi
fi

# ==============================================================================
# 步骤 1：准备隔离编译 worktree（仅从自有 Fork origin 检出）
# ==============================================================================
log "=== start (repo=$REPO remote=$REMOTE ref=$REF no_fetch=$NO_FETCH skip_web=$SKIP_WEB) ==="

RESOLVED_REF="$REF"
if [ "$NO_FETCH" = 0 ]; then
  fetched=0
  for i in 1 2 3 4 5; do
    if timeout 300 git -C "$REPO" fetch -q -- "$REMOTE" "$REF"; then
      fetched=1
      break
    fi
    log "git fetch $REMOTE $REF failed (try $i)"
    sleep $((i * 5))
  done
  [ "$fetched" = 1 ] || fail_pre_cutover repo "git fetch $REMOTE $REF 连续 5 次失败"
  if git -C "$REPO" rev-parse -q --verify "refs/remotes/$REMOTE/$REF^{commit}" >/dev/null 2>&1; then
    RESOLVED_REF="refs/remotes/$REMOTE/$REF"
  elif git -C "$REPO" rev-parse -q --verify "FETCH_HEAD^{commit}" >/dev/null 2>&1; then
    RESOLVED_REF="FETCH_HEAD"
  fi
fi

NEW=$(git -C "$REPO" rev-parse --verify "${RESOLVED_REF}^{commit}" 2>/dev/null || true)
[ -n "$NEW" ] || fail_pre_cutover repo "无法解析目标提交: $REF（已尝试 $RESOLVED_REF）"

# R4-02：严格校验 --worktree，拒绝删除或清理非本脚本受管的已有非空目录
WT_MARKER=".persona-fork-deploy-managed"
is_registered_repo_worktree() {
  local repo=$1 wt_path=$2
  python3 - "$repo" "$wt_path" <<'PY'
import os, subprocess, sys
repo = os.path.realpath(sys.argv[1])
target = os.path.realpath(sys.argv[2])
if target == repo:
    sys.exit(1)
out = subprocess.check_output(["git", "-C", repo, "worktree", "list", "--porcelain"], text=True)
wts = []
for line in out.splitlines():
    if line.startswith("worktree "):
        wts.append(os.path.realpath(line[len("worktree "):].strip()))
sys.exit(0 if target in wts else 1)
PY
}

mkdir -p "$(dirname "$WT")"
if [ -e "$WT" ]; then
  if [ -d "$WT" ] && [ -f "$WT/$WT_MARKER" ] && is_registered_repo_worktree "$REPO" "$WT"; then
    git -C "$WT" checkout -q --force --detach "$NEW" || fail_pre_cutover repo "worktree 检出 $NEW 失败"
    git -C "$WT" clean -fdx -e node_modules -e "$WT_MARKER" >/dev/null 2>&1 || true
  elif [ -d "$WT" ] && [ -z "$(ls -A "$WT" 2>/dev/null)" ]; then
    rmdir "$WT" || fail_pre_cutover repo "无法清理空目录 $WT"
    git -C "$REPO" worktree prune >/dev/null 2>&1 || true
    git -C "$REPO" worktree add -q --detach "$WT" "$NEW" || fail_pre_cutover repo "创建隔离 worktree $WT 失败"
    printf 'managed-by=persona-fork-deploy\n' > "$WT/$WT_MARKER"
  else
    fail_pre_cutover repo "拒绝修改或删除非空且非本脚本受管的目录：$WT（请指定空目录或新路径）"
  fi
else
  git -C "$REPO" worktree prune >/dev/null 2>&1 || true
  git -C "$REPO" worktree add -q --detach "$WT" "$NEW" || fail_pre_cutover repo "创建隔离 worktree $WT 失败"
  printf 'managed-by=persona-fork-deploy\n' > "$WT/$WT_MARKER"
fi

cd "$WT" || fail_pre_cutover repo "无法进入 worktree $WT"
NEW_SHORT=$(git rev-parse --short=10 HEAD)
NEW_DESC=$(git describe --always)
log "target commit=$NEW ($NEW_DESC)"

# ==============================================================================
# 步骤 2：现网状态只读检查
# ==============================================================================
AHEAD="?"
DRY_BLOCKERS=()
DRY_NOTES=()

record_precheck_issue() {
  local strict=$1 msg=$2
  if [ "$strict" = 1 ]; then
    fail_pre_cutover hub "$msg"
  fi
  DRY_BLOCKERS+=("$msg")
  log "dry-run BLOCKER: $msg"
}

check_live_preconditions() {
  local strict=$1
  if ! CUR=$(health_version 5); then
    record_precheck_issue "$strict" "现网 hub HTTP 非 200 或不可达（$HUB_URL）"
    return 0
  fi
  if [ "$(unit_state personad.service)" != "ACTIVE" ]; then
    record_precheck_issue "$strict" "personad.service 当前非 ACTIVE（$(unit_state personad.service)）"
  fi

  CUR_HASH=${CUR%%-*}
  CUR_COMMIT=$(git rev-parse -q --verify "${CUR_HASH}^{commit}" 2>/dev/null || true)
  log "running=$CUR (commit=${CUR_COMMIT:-unknown}) target=$NEW_SHORT ($NEW)"

  if [ -n "$CUR_COMMIT" ] && [ "$CUR_COMMIT" = "$NEW" ] && [ "$FORCE" = 0 ]; then
    if [ "$strict" = 1 ]; then
      result "hub ok 无需重复部署（运行中 $CUR 与目标提交一致；如需强制重部署请加 --force）"
      exit 0
    fi
    DRY_NOTES+=("运行中提交与目标提交一致（如实际部署需加 --force）")
  fi

  if [ -n "$CUR_COMMIT" ] && [ "$CUR_COMMIT" != "$NEW" ] && [ "$ALLOW_NON_ANCESTOR" = 0 ]; then
    if ! git merge-base --is-ancestor "$CUR_COMMIT" "$NEW"; then
      record_precheck_issue "$strict" "运行中的 $CUR_HASH 不是目标 $NEW_SHORT 的祖先（如确认跨分支请加 --allow-non-ancestor）"
    fi
  fi

  if [ -n "$CUR_COMMIT" ]; then
    AHEAD=$(git rev-list --count "$CUR_COMMIT..$NEW" 2>/dev/null || echo "?")
  fi

  local pre_m id line
  if ! pre_m=$(machines_status 5); then
    record_precheck_issue "$strict" "无法通过 HTTP 200 读取 /api/v1/machines"
  else
    for id in "${MACHINES[@]}"; do
      if [ "$SKIP_REMOTE" = 1 ] && [ "$id" = "$D2" ]; then
        DRY_NOTES+=("已跳过 $id 节点检查（--skip-remote）")
        continue
      fi
      line=$(machine_status_line "$id" "$pre_m" || true)
      if [ "$line" != "$id true $CUR" ]; then
        record_precheck_issue "$strict" "升级前节点 $id 不在线或版本不是 $CUR（当前：${line:-不在列表}）"
      fi
    done
  fi

  local hub_auto ext_auto
  hub_auto=$(hub_update_auto 5)
  ext_auto=$(ext_upgrades_auto 5)
  log "live auto-update check: hub/update.auto=$hub_auto extensions/upgrades.auto=$ext_auto"
}

if [ "$MODE" = "deploy" ]; then
  check_live_preconditions 1
fi

# ==============================================================================
# 步骤 3：编译 personad（禁用上游自更新 updateURL=""）与 web
# ==============================================================================
B=$(date -u +%Y%m%d%H%M)
BUILD_ID="${B}-$(date -u +%S)-$$"
V="${NEW_SHORT}-fork-${B}"
if [ -n "$OUTPUT_DIR" ]; then
  OUT="$OUTPUT_DIR"
else
  OUT="$STATE/build/$BUILD_ID"
fi
mkdir -p "$OUT"
log "build $V -> $OUT"

build_personad() {
  if [ -n "$TEST_FAKE_BUILD" ]; then
    [ -n "${MOCK_BUILD_SLEEP:-}" ] && sleep "$MOCK_BUILD_SLEEP"
    cat > "$OUT/personad" <<EOF
#!/usr/bin/env bash
if [ "\${1:-}" = "--version" ]; then echo "$V"; exit 0; fi
exit 0
EOF
    chmod 755 "$OUT/personad"
    return 0
  fi
  (
    cd "$WT/server" || exit 1
    timeout 20m go generate ./internal/runtimepkg || exit 1
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 timeout 30m go build -trimpath \
      -ldflags "-s -w -X main.version=$V -X main.channel=release -X main.build=$B -X main.commit=$NEW -X main.updateURL=" \
      -o "$OUT/personad" ./cmd/personad || exit 1
  )
}

build_web() {
  if [ -n "$TEST_FAKE_BUILD" ]; then
    mkdir -p "$OUT/.web-stage"
    printf '<!doctype html><title>%s</title>\n' "$V" > "$OUT/.web-stage/index.html"
    printf '%s\n' "$NEW" > "$OUT/.web-stage/.commit"
    tar -C "$OUT/.web-stage" -czf "$OUT/web.tgz" . || return 1
    rm -rf -- "$OUT/.web-stage"
    tar -tzf "$OUT/web.tgz" >/dev/null || return 1
    return 0
  fi
  (
    cd "$WT/web" || exit 1
    rm -rf -- dist || exit 1
    timeout 20m npm ci --no-audit --no-fund --loglevel=error || exit 1
    timeout 20m npm run build || exit 1
    [ -s dist/index.html ] || { echo "ERROR: web build missing dist/index.html" >&2; exit 1; }
    printf '%s\n' "$NEW" > dist/.commit || exit 1
    tar -C dist -czf "$OUT/web.tgz" . || exit 1
    tar -tzf "$OUT/web.tgz" >/dev/null || exit 1
  )
}

if ! build_personad; then
  fail_pre_cutover build "编译 personad 失败（$NEW_DESC）"
fi

BUILT_VER=$("$OUT/personad" --version 2>/dev/null | head -n 1 || true)
if [ "$BUILT_VER" != "$V" ]; then
  fail_pre_cutover build "编译出的 personad 版本号校验失败：得到 '${BUILT_VER}'，期望 '${V}'"
fi
log "personad build verified: version=$BUILT_VER"

BIN_SHA=$(sha256sum "$OUT/personad" | awk '{print $1}')
WEB_SHA=""
if [ "$SKIP_WEB" = 0 ]; then
  if ! build_web; then
    fail_pre_cutover build "编译网页失败（$NEW_DESC）"
  fi
  WEB_SHA=$(sha256sum "$OUT/web.tgz" | awk '{print $1}')
fi

python3 - "$OUT/BUILD_MANIFEST.json" "$V" "$B" "$NEW" "$BIN_SHA" "$WEB_SHA" "$SKIP_WEB" <<'PY'
import datetime, json, pathlib, sys
m = {
    "format_version": 1,
    "built_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    "version": sys.argv[2],
    "build": sys.argv[3],
    "commit": sys.argv[4],
    "binary_sha256": sys.argv[5],
    "web_sha256": sys.argv[6] if sys.argv[7] == "0" else None,
    "skip_web": sys.argv[7] == "1",
}
pathlib.Path(sys.argv[1]).write_text(json.dumps(m, indent=2) + "\n", encoding="utf-8")
PY

if [ "$SKIP_WEB" = 0 ]; then
  ( cd "$OUT" && sha256sum personad web.tgz BUILD_MANIFEST.json > SHA256SUMS ) || fail_pre_cutover build "生成 SHA256SUMS 失败"
else
  ( cd "$OUT" && sha256sum personad BUILD_MANIFEST.json > SHA256SUMS ) || fail_pre_cutover build "生成 SHA256SUMS 失败"
fi

if [ -z "$OUTPUT_DIR" ] && [ -d "$STATE/build" ]; then
  mapfile -t old_builds < <(ls -1 "$STATE/build" | grep -E '^[0-9]{12}(-[0-9]{2}-[0-9]+)?$' | sort | head -n -3 || true)
  for d in "${old_builds[@]}"; do
    [ -n "$d" ] && rm -rf -- "${STATE:?}/build/$d" || true
  done
fi

if [ "$MODE" = "build-only" ]; then
  result "build-only ok version=$V commit=$NEW out=$OUT"
  echo "BUILD_VERSION=$V"
  echo "BUILD_COMMIT=$NEW"
  echo "BUILD_BINARY=$OUT/personad"
  echo "BUILD_MANIFEST=$OUT/BUILD_MANIFEST.json"
  [ "$SKIP_WEB" = 0 ] && echo "BUILD_WEB_TGZ=$OUT/web.tgz"
  echo "BUILD_SHA256SUMS=$OUT/SHA256SUMS"
  exit 0
fi

# ---------- --dry-run 严格只读预检 ----------
if [ "$MODE" = "dry-run" ]; then
  check_live_preconditions 0
  if dry_dbs=$(db_list 2>/dev/null); then
    log "dry-run check: postgres reachable"
    if ! grep -qx "persona" <<<"$dry_dbs"; then
      DRY_BLOCKERS+=("核心数据库 persona 不存在")
    fi
    for db in "${DBS[@]}"; do
      if grep -qx "$db" <<<"$dry_dbs"; then
        if ! migrations_list "$db" >/dev/null 2>&1; then
          DRY_BLOCKERS+=("读不到 $db 迁移记录")
        fi
      fi
    done
  else
    DRY_BLOCKERS+=("无法连接 postgres（persona-postgres）")
  fi

  if [ "$SKIP_REMOTE" = 0 ]; then
    if ! "${SSH[@]}" "$D2" true >/dev/null 2>&1; then
      DRY_BLOCKERS+=("ssh $D2 不通")
    fi
  else
    DRY_NOTES+=("已跳过 ssh $D2 连通检查（--skip-remote）")
  fi

  if [ ! -d "$PH" ] || [ ! -d "$PH/web" ]; then
    DRY_BLOCKERS+=("现网目录 $PH 或 $PH/web 不存在")
  else
    avail_kb=$(df -Pk "$PH" | awk 'NR==2{print $4}')
    if [ -z "$avail_kb" ] || [ "$avail_kb" -le "$MIN_FREE_KB" ]; then
      DRY_BLOCKERS+=("$PH 可用磁盘不足：${avail_kb:-0} KiB <= ${MIN_FREE_KB} KiB")
    fi
  fi

  if [ "${#DRY_BLOCKERS[@]}" -gt 0 ]; then
    for b in "${DRY_BLOCKERS[@]}"; do
      echo "DRY_RUN_BLOCKER=$b" >&2
    done
    result "dry-run failed: ${#DRY_BLOCKERS[@]} 个阻断项（未改动现网）：${DRY_BLOCKERS[*]}"
    exit 1
  fi

  result "dry-run ok version=$V commit=$NEW out=$OUT（全部预检通过，未改动现网）"
  echo "DRY_RUN_VERSION=$V"
  echo "DRY_RUN_COMMIT=$NEW"
  echo "DRY_RUN_BINARY=$OUT/personad"
  echo "DRY_RUN_MANIFEST=$OUT/BUILD_MANIFEST.json"
  exit 0
fi

# ==============================================================================
# 步骤 4：线上替换前暂存与全量预检（线上此时尚未改动）
# ==============================================================================
d2_ver=$("${SCP[@]}" "$OUT/personad" "$D2:.persona-hub/bin/personad.new" && \
  "${SSH[@]}" "$D2" 'chmod 755 ~/.persona-hub/bin/personad.new && ~/.persona-hub/bin/personad.new --version') || \
  fail_pre_cutover deploy "传 personad.new 到 $D2 或远端版本校验失败"
grep -qx "$V" <<<"$d2_ver" || \
  fail_pre_cutover deploy "传 personad.new 到 $D2 或远端版本校验失败"

install -m 755 "$OUT/personad" "$PH/bin/personad.new" || fail_pre_cutover deploy "放置本地 personad.new 失败"
rm -rf -- "$PH/web.new"
mkdir -p "$PH/web.new" && tar -xzf "$OUT/web.tgz" -C "$PH/web.new" && chmod 755 "$PH/web.new" || fail_pre_cutover deploy "解压 web.new 失败"

pre_dbs=$(db_list) || fail_pre_cutover deploy "连不上数据库（persona-postgres）"
grep -qx "persona" <<<"$pre_dbs" || fail_pre_cutover deploy "核心业务库 persona 不存在"
for db in "${DBS[@]}"; do
  grep -qx "$db" <<<"$pre_dbs" || continue
  migrations_list "$db" >/dev/null || fail_pre_cutover deploy "读不到 $db 迁移记录"
done
"${SSH[@]}" "$D2" true || fail_pre_cutover deploy "ssh $D2 不通"
[ -d "$PH/web" ] || fail_pre_cutover deploy "现网 $PH/web 目录不存在"
[ "$(df -Pk "$PH" | awk 'NR==2{print $4}')" -gt "$MIN_FREE_KB" ] || fail_pre_cutover deploy "$PH 所在磁盘剩余不足"

TS="${PERSONA_TEST_BACKUP_TS:-$(date +%Y%m%d-%H%M%S)}"
BK="$BK_ROOT/$TS"
mkdir -p "$BK_ROOT" || fail_pre_cutover backup "创建备份根目录 $BK_ROOT 失败"

# ==============================================================================
# 步骤 5：严格确认停服并登记阶段（同一保护区，消除停服后未登记中断窗口，R3-02）
# ==============================================================================
log "stop personad for consistent backup"
enter_critical_section
if ! stop_and_confirm_stopped; then
  leave_critical_section 0
  fail_pre_cutover backup "无法确认停服（$STOP_ERR），已中止且未改动数据"
fi
DEPLOY_PHASE="STOPPED_FOR_BACKUP"
leave_critical_section 1

if ! create_backup_snapshot "$BK" "$CUR" "${CUR_COMMIT:-unknown}"; then
  TERMINATION_REASON="创建停服一致性备份快照 $BK 失败"
  exit 1
fi
BACKED=("${LAST_CREATED_DBS[@]}")
DEPLOY_PHASE="BACKED_UP"
log "backup complete & verified: $BK (dbs=${BACKED[*]})"

# ==============================================================================
# 步骤 6：切换二进制与网页、启动新版本（R2-05：先登记网页恢复责任再动目录）
# ==============================================================================
DEPLOY_PHASE="SWITCHING"
if ! "${SSH[@]}" "$D2" 'mv -f ~/.persona-hub/bin/personad.new ~/.persona-hub/bin/personad'; then
  TERMINATION_REASON="$D2 替换 personad 失败"
  exit 1
fi
if ! mv -f "$PH/bin/personad.new" "$PH/bin/personad"; then
  TERMINATION_REASON="devbox1 替换 personad 失败"
  exit 1
fi

# R2-05：在第一个可能修改 $PH/web 的操作前标记 WEB_STAGE=1，彻底消除中断窗口
WEB_STAGE=1
rm -rf -- "$PH/web.prev"
if ! mv "$PH/web" "$PH/web.prev"; then
  TERMINATION_REASON="移走旧 web 目录失败"
  exit 1
fi
if ! mv "$PH/web.new" "$PH/web"; then
  TERMINATION_REASON="替换新 web 目录失败"
  exit 1
fi
WEB_STAGE=2

log "start personad ($V)"
"$SYSTEMCTL_BIN" --user reset-failed personad.service personad.socket 2>/dev/null || true
if ! "$SYSTEMCTL_BIN" --user start personad.socket personad.service; then
  TERMINATION_REASON="启动新版本服务失败"
  exit 1
fi

# ==============================================================================
# 步骤 7：严格 180s 单调上限健康/节点校验
# ==============================================================================
if ! verify_live "$V"; then
  TERMINATION_REASON="新版本 $NEW_DESC 健康检查不通过（$VERIFY_ERR）"
  exit 1
fi
DEPLOY_PHASE="VERIFIED"

# ==============================================================================
# 步骤 8：部署后只读统计、通知与旧备份保留（非阻断）
# ==============================================================================
HUB_AUTO_AFTER=$(hub_update_auto 5)
EXT_AUTO_AFTER=$(ext_upgrades_auto 5)

MIG_BEFORE=""
MIG_AFTER=""
NEW_MIG="无"
NEW_DBS=""

if mig_before_tmp=$(
  for db in "${BACKED[@]}"; do
    [ -f "$BK/$db.migrations" ] && sed "s/^/$db:/" "$BK/$db.migrations"
  done | sort
); then
  MIG_BEFORE="$mig_before_tmp"
fi

mig_after_lines=()
mig_after_ok=1
if after_all=$(db_list 2>/dev/null); then
  for db in "${DBS[@]}"; do
    if grep -qx "$db" <<<"$after_all"; then
      if db_migs=$(migrations_list "$db" 2>/dev/null); then
        while IFS= read -r m; do
          [ -n "$m" ] && mig_after_lines+=("$db:$m")
        done <<<"$db_migs"
      else
        mig_after_ok=0
        POST_WARNINGS+=("部署后读取 $db 迁移记录失败")
      fi
    fi
  done
  NEW_DBS=$(grep -vxFf "$BK/databases" <<<"$after_all" | tr '\n' ' ' || true)
else
  mig_after_ok=0
  POST_WARNINGS+=("部署后查询数据库列表失败")
fi

if [ "$mig_after_ok" = 1 ]; then
  if [ "${#mig_after_lines[@]}" -gt 0 ]; then
    MIG_AFTER=$(printf '%s\n' "${mig_after_lines[@]}" | sort)
  fi
  NEW_MIG=$(comm -13 <(printf '%s\n' "$MIG_BEFORE") <(printf '%s\n' "$MIG_AFTER") | tr '\n' ' ' || true)
  [ -z "${NEW_MIG// /}" ] && NEW_MIG="无"
else
  NEW_MIG="查询告警（详见日志）"
fi

result "deploy ok $CUR -> $V (ahead=$AHEAD hub_auto=$HUB_AUTO_AFTER ext_auto=$EXT_AUTO_AFTER new_mig=$NEW_MIG backup=$BK)"
notify "Persona Fork（devbox1）手工部署成功：$CUR -> $V（+$AHEAD 提交）。
节点在线一致；hub.auto=$HUB_AUTO_AFTER，ext.auto=$EXT_AUTO_AFTER。
数据库迁移：$NEW_MIG${NEW_DBS:+；新库：$NEW_DBS}
回滚备份：$BK"

if [ -d "$BK_ROOT" ]; then
  mapfile -t complete_bks < <(
    for d in "$BK_ROOT"/[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]-[0-9][0-9][0-9][0-9][0-9][0-9]; do
      [ -f "$d/COMPLETE" ] && basename "$d"
    done | sort
  )
  total_bks="${#complete_bks[@]}"
  if [ "$total_bks" -gt "$KEEP" ]; then
    prune_n=$((total_bks - KEEP))
    for ((idx = 0; idx < prune_n; idx++)); do
      old_bk="${complete_bks[$idx]}"
      if ! rm -rf -- "${BK_ROOT:?}/$old_bk"; then
        POST_WARNINGS+=("清理旧备份 $old_bk 失败")
      fi
    done
  fi
fi

exit 0
