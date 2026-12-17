#!/usr/bin/env bash
# ==============================================================================
# scripts/fork-isolated-e2e.sh
# 自有 Persona Fork 1:1 真实配置隔离 E2E 验活框架
# ==============================================================================
#
# 设计目标与安全红线：
#   1. 完全隔离运行：在 /tmp/persona-fork-e2e-XXXXXX 临时目录启动隔离 personad 与
#      独立临时 Postgres（persona_e2e + persona_e2e_gotest 双库），绑定随机空闲
#      loopback 端口（禁止 18660/18661/18662）；隔离进程与全部 Go 契约探测/执行
#      均通过 env -i 限定在临时 HOME / PERSONA_HOME / TMPDIR / 隔离测试库内运行。
#   2. 二进制与源码同提交强绑定：外部 --binary 强制要求合法 BUILD_MANIFEST.json
#      （校验 format_version、binary_sha256、version 与完整 40 位 commit == REPO HEAD），
#      不受 --skip-go-contracts 影响，缺失即 FAIL。
#   3. 严格结构化验收矩阵（PASS / FAIL / BASELINE-SKIP / UNVERIFIED / SKIP）：
#      - 拒绝 --strict-contracts 与 --skip-go-contracts 互斥组合（exit 2）
#      - 逐项业务契约分别验证：go test -list 枚举集 == go test -json 通过集，且所有顶层与
#        子测试 fail=0 且 skip=0
#      - 显式回收并核验进程组、本地 PG（保存的真实 PID）与 Docker 容器（区分删除与查询失败）
#      - 生产 personad.service 有效正整数 MainPID 与 NRestarts 前后严格一致
# ==============================================================================
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

export PATH="$HOME/.gvm/gos/go1.25.12/bin:$HOME/.nvm/versions/node/v22.22.2/bin:$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin"
export GOTOOLCHAIN="${GOTOOLCHAIN:-auto}"
export GOSUMDB="${GOSUMDB:-sum.golang.org}"
export GOFLAGS=""
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
export DBUS_SESSION_BUS_ADDRESS="${DBUS_SESSION_BUS_ADDRESS:-unix:path=$XDG_RUNTIME_DIR/bus}"
export LC_ALL=C

# 预先记录主机 Go 缓存目录（仅用于加速编译，绝不泄露业务环境变量）
HOST_GOCACHE=$(go env GOCACHE 2>/dev/null || echo "$HOME/.cache/go-build")
HOST_GOMODCACHE=$(go env GOMODCACHE 2>/dev/null || echo "$HOME/go/pkg/mod")
HOST_GOPATH=$(go env GOPATH 2>/dev/null || echo "$HOME/go")

BINARY=""
BUILD_MANIFEST=""
SOURCE_MANAGER_JSON="$HOME/.persona-hub/managers/assistant/manager.json"
USE_PROD_CONFIG=1
STRICT_CONTRACTS=0
SKIP_GO_CONTRACTS=0
ALLOW_NO_SYSTEMD=0
KEEP_TMPDIR=0
JSON_REPORT=""
SANITIZE_SRC=""
SANITIZE_DST=""
SELF_TEST_CLEANUP=0
SELF_TEST_CLEANUP_WAIT=0
SELF_TEST_DOCKER_FAIL=0
SELF_TEST_GO_ENV=0

usage() {
  cat <<'EOF'
用法：
  scripts/fork-isolated-e2e.sh [选项]

选项：
  --binary <path>               指定已编译的 personad 二进制（必须配套合法 BUILD_MANIFEST.json）
  --build-manifest <path>       指定 BUILD_MANIFEST.json（默认自动定位二进制同目录）
  --repo <dir>                  指定与被测二进制同 commit 的源码目录（默认脚本所在仓库根目录）
  --source-manager-json <path>  脱敏来源 manager.json（默认 ~/.persona-hub/managers/assistant/manager.json）
  --no-prod-config              不读取现网 manager.json，使用内置 Fork 推荐隔离配置
  --strict-contracts            强门禁：要求 Stream A & B 全部新增业务契约均存在且 -race PASS（与 --skip-go-contracts 互斥）
  --skip-go-contracts           跳过 Go 集成/单测契约检查（禁止与 --strict-contracts 同用）
  --allow-no-systemd            无 systemd 环境豁免生产状态核验（记 SKIP 而非 FAIL）
  --keep-tmpdir                 调试用：保留临时目录（仍会停止并验证清理全部进程/容器）
  --json-report <path>          输出 JSON 格式验收报告到指定路径
  --sanitize-only <src> <dst>   仅执行 manager.json 脱敏并写入 <dst>
  --self-test-cleanup           自测多级子进程树正常 EXIT 清理
  --self-test-cleanup-wait      自测多级子进程树等待信号中断清理
  --self-test-docker-fail       自测 Docker 清理与查询同时失败时必须报清理错误（非零）
  --self-test-go-env            自测 Go 探测/执行隔离环境变量注入
  -h, --help                    显示此帮助
EOF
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
    --binary) require_arg "$1" "${2:-}"; BINARY="$2"; shift 2 ;;
    --build-manifest) require_arg "$1" "${2:-}"; BUILD_MANIFEST="$2"; shift 2 ;;
    --repo) require_arg "$1" "${2:-}"; REPO_ROOT="$2"; shift 2 ;;
    --source-manager-json) require_arg "$1" "${2:-}"; SOURCE_MANAGER_JSON="$2"; shift 2 ;;
    --no-prod-config) USE_PROD_CONFIG=0; shift ;;
    --strict-contracts) STRICT_CONTRACTS=1; shift ;;
    --skip-go-contracts) SKIP_GO_CONTRACTS=1; shift ;;
    --allow-no-systemd) ALLOW_NO_SYSTEMD=1; shift ;;
    --keep-tmpdir) KEEP_TMPDIR=1; shift ;;
    --json-report) require_arg "$1" "${2:-}"; JSON_REPORT="$2"; shift 2 ;;
    --sanitize-only)
      require_arg "--sanitize-only <src>" "${2:-}"
      require_arg "--sanitize-only <dst>" "${3:-}"
      SANITIZE_SRC="$2"
      SANITIZE_DST="$3"
      shift 3
      ;;
    --self-test-cleanup) SELF_TEST_CLEANUP=1; shift ;;
    --self-test-cleanup-wait) SELF_TEST_CLEANUP=1; SELF_TEST_CLEANUP_WAIT=1; shift ;;
    --self-test-docker-fail) SELF_TEST_DOCKER_FAIL=1; shift ;;
    --self-test-go-env) SELF_TEST_GO_ENV=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "ERROR: 未知参数: $1" >&2; usage >&2; exit 2 ;;
  esac
done

# R2-07：严格模式与跳过 Go 契约严格互斥
if [ "$STRICT_CONTRACTS" = 1 ] && [ "$SKIP_GO_CONTRACTS" = 1 ]; then
  echo "ERROR: --strict-contracts 与 --skip-go-contracts 互斥，严格验收模式禁止跳过 Go 业务契约" >&2
  exit 2
fi

# ---------- 脱敏函数 ----------
sanitize_manager_config() {
  local src=$1 dst=$2 use_src=$3
  python3 - "$src" "$dst" "$use_src" <<'PY'
import json, os, pathlib, sys

src_path, dst_path, use_src = sys.argv[1], sys.argv[2], sys.argv[3] == "1"

SENSITIVE_KEYWORDS = (
    "token", "secret", "password", "passwd", "key", "dsn", "uri",
    "cookie", "auth", "database_url", "webhook", "app_id", "app_secret",
    "credential", "private", "cert", "ssh_host", "remote_bin",
)

def strip_sensitive(obj):
    if isinstance(obj, dict):
        out = {}
        for k, v in obj.items():
            kl = k.lower()
            if any(w in kl for w in SENSITIVE_KEYWORDS):
                continue
            out[k] = strip_sensitive(v)
        return out
    if isinstance(obj, list):
        return [strip_sensitive(x) for x in obj]
    return obj

default_rules = [
    {
        "name": "confirm-ol-send-messages",
        "executables": ["ol", "ol.sh"],
        "regex": r"(?i)(?:^|[\s;&|('\"])(?:[^\s;&|'\"()]*/)?ol(?:\.sh)?\s+(?:POST|PUT|PATCH|DELETE)\s+['\"]?/(?:conversations/[^/\s'\"]+/(?:messages|encrypted-messages|files|images|videos|audios|stickers|scheduled-messages|location)|messages|threads)(?:[\s'\"?;&|)/]|$)",
        "action": "confirm",
        "reason": "Sending Feishu messages via ol CLI requires confirmation",
    },
    {
        "name": "confirm-lark-cli-im-outbound",
        "prefix": ["lark-cli", "im"],
        "regex": r"(?:^|\s)(?:\+messages-send|\+messages-reply|messages/(?:forward|merge_forward|urgent|delete)|threads/forward|reactions)(?:\s|$|[;&|)'\"])",
        "action": "confirm",
        "reason": "Sending Feishu messages via lark-cli requires confirmation",
    },
]

out = {
    "machines": [],
    "inbox": {
        "agent": {"enabled": False},
        "hard_filter": {"lark": True},
    },
    "connector_gate": [],
    "assistant": {
        "command_gate": {
            "relax_non_gated_bypass_scripts": True,
            "allow_local_download_paths": True,
            "allow_inbox_local_readonly_bash": True,
            "rules": default_rules,
        }
    },
}

if use_src and src_path and os.path.isfile(src_path):
    with open(src_path, "r", encoding="utf-8") as f:
        raw = json.load(f)
    cleaned = strip_sensitive(raw)
    if isinstance(cleaned.get("connector_gate"), list):
        out["connector_gate"] = cleaned["connector_gate"]
    src_cg = (cleaned.get("assistant") or {}).get("command_gate")
    if isinstance(src_cg, dict):
        merged_cg = dict(out["assistant"]["command_gate"])
        merged_cg.update(src_cg)
        if not merged_cg.get("rules"):
            merged_cg["rules"] = default_rules
        out["assistant"]["command_gate"] = merged_cg

out["machines"] = []
out.pop("database_name", None)
out.pop("database_url", None)
out.pop("notify", None)
out.setdefault("inbox", {})["agent"] = {"enabled": False}

dst = pathlib.Path(dst_path)
dst.parent.mkdir(parents=True, exist_ok=True)
dst.write_text(json.dumps(out, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
os.chmod(dst, 0o600)
PY
}

if [ -n "$SANITIZE_SRC" ]; then
  sanitize_manager_config "$SANITIZE_SRC" "$SANITIZE_DST" 1
  exit 0
fi

# ---------- 生产 personad.service 有效数字状态读取 ----------
read_prod_state() {
  if ! command -v systemctl >/dev/null 2>&1; then
    echo "ERR systemctl_missing"
    return 0
  fi
  local out rc=0
  set +e
  out=$(systemctl --user show personad.service -p ActiveState -p MainPID -p NRestarts 2>/dev/null)
  rc=$?
  set -e
  if [ "$rc" -ne 0 ] || [ -z "$out" ]; then
    echo "ERR systemctl_query_failed"
    return 0
  fi
  local state pid restarts
  state=$(awk -F= '$1=="ActiveState"{print $2}' <<<"$out")
  pid=$(awk -F= '$1=="MainPID"{print $2}' <<<"$out")
  restarts=$(awk -F= '$1=="NRestarts"{print $2}' <<<"$out")
  if ! [[ "$pid" =~ ^[0-9]+$ ]] || [ "$pid" -le 0 ] || ! [[ "$restarts" =~ ^[0-9]+$ ]]; then
    echo "ERR invalid_state(active=${state:-empty},pid=${pid:-empty},restarts=${restarts:-empty})"
    return 0
  fi
  echo "OK $pid $restarts"
}

# ---------- 隔离资源生命周期与严格回收核验（R2-10） ----------
WORK=$(mktemp -d /tmp/persona-fork-e2e-XXXXXX)
chmod 700 "$WORK"
HUB_PID=""
PG_MODE=""
PG_BIN=""
PG_DATA=""
PG_PID=""
PG_CONTAINER=""
DOCKER_CMD=()
RESOURCES_STOPPED=0
CLEANUP_ERRORS=()

stop_isolated_resources() {
  [ "$RESOURCES_STOPPED" = 1 ] && [ "${#CLEANUP_ERRORS[@]}" -eq 0 ] && return 0
  [ "$RESOURCES_STOPPED" = 1 ] && return 1
  RESOURCES_STOPPED=1
  CLEANUP_ERRORS=()

  if [ -n "$HUB_PID" ]; then
    kill -TERM -- "-$HUB_PID" 2>/dev/null || kill -TERM "$HUB_PID" 2>/dev/null || true
    for _ in $(seq 1 24); do
      if ! kill -0 -- "-$HUB_PID" 2>/dev/null && ! kill -0 "$HUB_PID" 2>/dev/null; then
        break
      fi
      sleep 0.25
    done
    if kill -0 -- "-$HUB_PID" 2>/dev/null || kill -0 "$HUB_PID" 2>/dev/null; then
      kill -KILL -- "-$HUB_PID" 2>/dev/null || kill -KILL "$HUB_PID" 2>/dev/null || true
      sleep 0.2
    fi
    wait "$HUB_PID" 2>/dev/null || true
    if kill -0 -- "-$HUB_PID" 2>/dev/null || kill -0 "$HUB_PID" 2>/dev/null; then
      CLEANUP_ERRORS+=("隔离进程组 $HUB_PID 未退出")
    fi
    HUB_PID=""
  fi

  # R2-10：本地 PG 使用启动时已记录的 PG_PID（以及停前读取的 postmaster.pid）独立核验
  if [ "$PG_MODE" = "local" ] && [ -n "$PG_BIN" ] && [ -d "$PG_DATA" ]; then
    local saved_pid="$PG_PID"
    if [ -z "$saved_pid" ] && [ -f "$PG_DATA/postmaster.pid" ]; then
      saved_pid=$(head -n 1 "$PG_DATA/postmaster.pid" 2>/dev/null || true)
    fi
    local stop_rc=0
    set +e
    "$PG_BIN/pg_ctl" -D "$PG_DATA" -m immediate stop >/dev/null 2>&1
    stop_rc=$?
    set -e
    if [[ "$saved_pid" =~ ^[0-9]+$ ]]; then
      if kill -0 "$saved_pid" 2>/dev/null; then
        kill -KILL "$saved_pid" 2>/dev/null || true
        sleep 0.2
      fi
      if kill -0 "$saved_pid" 2>/dev/null; then
        CLEANUP_ERRORS+=("临时 Postgres 进程 $saved_pid 仍存活")
      fi
    elif [ "$stop_rc" -ne 0 ]; then
      CLEANUP_ERRORS+=("临时 Postgres 停止失败且无法获取 PG_PID (pg_ctl rc=$stop_rc)")
    fi
  elif [ "$PG_MODE" = "docker" ] && [ -n "$PG_CONTAINER" ] && [ "${#DOCKER_CMD[@]}" -gt 0 ]; then
    local rm_rc=0 ps_rc=0 ps_out=""
    set +e
    "${DOCKER_CMD[@]}" rm -f "$PG_CONTAINER" >/dev/null 2>&1
    rm_rc=$?
    ps_out=$("${DOCKER_CMD[@]}" ps -a --format '{{.Names}}' 2>/dev/null)
    ps_rc=$?
    set -e
    if [ "$ps_rc" -ne 0 ]; then
      CLEANUP_ERRORS+=("无法核验临时容器 $PG_CONTAINER 状态 (rm_rc=$rm_rc, ps_rc=$ps_rc)")
    elif grep -qx "$PG_CONTAINER" <<<"$ps_out"; then
      CLEANUP_ERRORS+=("临时容器 $PG_CONTAINER 仍存在 (rm_rc=$rm_rc)")
    elif [ "$rm_rc" -ne 0 ]; then
      # rm 失败但 ps 明确成功且确认容器已不存在（例如 --rm 已自动回收），仅记录日志
      :
    fi
    PG_CONTAINER=""
  fi

  [ "${#CLEANUP_ERRORS[@]}" -eq 0 ]
}

cleanup() {
  local rc=$?
  trap '' EXIT INT TERM HUP
  stop_isolated_resources || true

  if [ "$KEEP_TMPDIR" = 0 ] && [ -n "$WORK" ] && [[ "$WORK" == /tmp/persona-fork-e2e-* ]]; then
    rm -rf -- "$WORK" || CLEANUP_ERRORS+=("临时目录 $WORK 删除失败")
  elif [ "$KEEP_TMPDIR" = 1 ]; then
    echo "INFO: 已按 --keep-tmpdir 保留临时目录：$WORK" >&2
  fi

  if [ "$rc" -eq 0 ] && [ "${#CLEANUP_ERRORS[@]}" -ne 0 ]; then
    echo "ERROR: 资源清理存在残留或无法核验：${CLEANUP_ERRORS[*]}" >&2
    exit 1
  fi
  exit "$rc"
}

trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# ---------- 隔离 Go 环境统一封装（R2-08：list 与 test 共用同一套 env -i 隔离配置） ----------
E2E_HOME="$WORK/fake-home"
E2E_PH="$WORK/persona-home"
E2E_TMP="$WORK/tmp"
mkdir -p "$E2E_HOME" "$E2E_PH/managers/assistant" "$E2E_TMP" "$WORK/gotmp"
chmod 700 "$E2E_HOME" "$E2E_PH" "$E2E_TMP" "$WORK/gotmp"

run_isolated_go() {
  local dsn=$1
  shift
  env -i \
    PATH="$PATH" \
    HOME="$E2E_HOME" \
    PERSONA_HOME="$E2E_PH" \
    TMPDIR="$WORK/gotmp" \
    PERSONA_TEST_DATABASE_URL="$dsn" \
    GOCACHE="$HOST_GOCACHE" \
    GOMODCACHE="$HOST_GOMODCACHE" \
    GOPATH="$HOST_GOPATH" \
    GOTOOLCHAIN="auto" \
    GOSUMDB="sum.golang.org" \
    GOFLAGS="" \
    LANG="en_US.UTF-8" \
    LC_ALL="C" \
    "$@"
}

# ---------- 自动化自测专用模式（供 test_fork_scripts.sh 调用） ----------
if [ "$SELF_TEST_CLEANUP" = 1 ]; then
  PRE_STATE=$(read_prod_state)
  setsid bash -c 'sleep 120 & echo $! > "$1"; wait' _ "$WORK/grandchild.pid" >/dev/null 2>&1 &
  HUB_PID=$!
  for _ in $(seq 1 40); do
    [ -s "$WORK/grandchild.pid" ] && break
    sleep 0.05
  done
  GRANDCHILD_PID=$(cat "$WORK/grandchild.pid" 2>/dev/null || true)
  echo "SELF_TEST_WORK=$WORK"
  echo "SELF_TEST_PGID=$HUB_PID"
  echo "SELF_TEST_GRANDCHILD_PID=$GRANDCHILD_PID"
  if [ "$SELF_TEST_CLEANUP_WAIT" = 1 ]; then
    echo "SELF_TEST_READY=1"
    sleep 60
  fi
  POST_STATE=$(read_prod_state)
  [ "$PRE_STATE" = "$POST_STATE" ] || { echo "ERROR: 生产状态变化 ($PRE_STATE -> $POST_STATE)" >&2; exit 1; }
  exit 0
fi

if [ "$SELF_TEST_DOCKER_FAIL" = 1 ]; then
  PG_MODE="docker"
  PG_CONTAINER="mock-unremovable-container"
  DOCKER_CMD=(false)
  if stop_isolated_resources; then
    echo "ERROR: expected docker cleanup failure to return non-zero" >&2
    exit 1
  fi
  echo "SELF_TEST_DOCKER_ERRORS=${CLEANUP_ERRORS[*]}"
  # 清空以便 EXIT 正常退出 0（已验证 stop_isolated_resources 返回非零并记录错误）
  CLEANUP_ERRORS=()
  exit 0
fi

if [ "$SELF_TEST_GO_ENV" = 1 ]; then
  run_isolated_go "postgres://isolated:x@127.0.0.1:54399/persona_e2e_gotest?sslmode=disable" env
  exit 0
fi

# ---------- 结构化验收记录表 ----------
CHECK_IDS=()
CHECK_NAMES=()
CHECK_STATUSES=()
CHECK_DETAILS=()
FAIL_COUNT=0
PASS_COUNT=0
SKIP_COUNT=0

record_check() {
  local id=$1 name=$2 status=$3 detail=$4
  CHECK_IDS+=("$id")
  CHECK_NAMES+=("$name")
  CHECK_STATUSES+=("$status")
  CHECK_DETAILS+=("$detail")
  case "$status" in
    PASS) PASS_COUNT=$((PASS_COUNT + 1)) ;;
    FAIL|UNVERIFIED) FAIL_COUNT=$((FAIL_COUNT + 1)) ;;
    *)    SKIP_COUNT=$((SKIP_COUNT + 1)) ;;
  esac
  printf '[E2E][%-13s] %-34s | %s\n' "$status" "$id" "$detail" >&2
}

print_report() {
  echo ""
  echo "============================================================================================================"
  echo "Persona Fork 1:1 隔离 E2E 验收报告"
  echo "============================================================================================================"
  printf '%-4s | %-34s | %-13s | %s\n' "No." "Check" "Status" "Detail"
  echo "-----+------------------------------------+---------------+-------------------------------------------------"
  local i
  for i in "${!CHECK_IDS[@]}"; do
    printf '%-4s | %-34s | %-13s | %s\n' "$((i + 1))" "${CHECK_IDS[$i]}" "${CHECK_STATUSES[$i]}" "${CHECK_DETAILS[$i]}"
  done
  echo "============================================================================================================"
  echo "汇总：PASS=$PASS_COUNT  FAIL=$FAIL_COUNT  SKIP/BASELINE-SKIP=$SKIP_COUNT"
  echo "============================================================================================================"

  if [ -n "$JSON_REPORT" ]; then
    python3 - "$JSON_REPORT" "${#CHECK_IDS[@]}" \
      "${CHECK_IDS[@]}" "${CHECK_NAMES[@]}" "${CHECK_STATUSES[@]}" "${CHECK_DETAILS[@]}" <<'PY'
import json, pathlib, sys
out_path = pathlib.Path(sys.argv[1])
n = int(sys.argv[2])
rest = sys.argv[3:]
ids, names, statuses, details = rest[0:n], rest[n:2*n], rest[2*n:3*n], rest[3*n:4*n]
rows = [
    {"id": ids[i], "name": names[i], "status": statuses[i], "detail": details[i]}
    for i in range(n)
]
summary = {
    "pass": sum(1 for r in rows if r["status"] == "PASS"),
    "fail": sum(1 for r in rows if r["status"] in ("FAIL", "UNVERIFIED")),
    "skip": sum(1 for r in rows if r["status"] not in ("PASS", "FAIL", "UNVERIFIED")),
    "checks": rows,
}
out_path.parent.mkdir(parents=True, exist_ok=True)
out_path.write_text(json.dumps(summary, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
PY
  fi
}

pick_free_port() {
  python3 - <<'PY'
import socket
FORBIDDEN = {18660, 18661, 18662}
for _ in range(50):
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
    if port not in FORBIDDEN:
        print(port)
        raise SystemExit(0)
raise SystemExit("unable to allocate isolated port")
PY
}

# ---------- 步骤 1：记录有效生产基线并分配隔离端口 ----------
PRE_PROD_RAW=$(read_prod_state)
PRE_PROD_KIND=$(awk '{print $1}' <<<"$PRE_PROD_RAW")
PRE_PID=$(awk '{print $2}' <<<"$PRE_PROD_RAW")
PRE_RESTARTS=$(awk '{print $3}' <<<"$PRE_PROD_RAW")

HUB_PORT=$(pick_free_port)
PG_PORT=$(pick_free_port)
while [ "$PG_PORT" = "$HUB_PORT" ]; do
  PG_PORT=$(pick_free_port)
done

if [ "$HUB_PORT" = "18660" ] || [ "$PG_PORT" = "18661" ]; then
  record_check "prod_isolation_guard" "隔离端口与生产快照" "FAIL" "端口冲突：hub=$HUB_PORT pg=$PG_PORT"
  print_report
  exit 1
elif [ "$PRE_PROD_KIND" = "OK" ]; then
  record_check "prod_isolation_guard" "隔离端口与生产快照" "PASS" "hub=127.0.0.1:$HUB_PORT pg=127.0.0.1:$PG_PORT prod(MainPID=$PRE_PID,NRestarts=$PRE_RESTARTS)"
elif [ "$ALLOW_NO_SYSTEMD" = 1 ]; then
  record_check "prod_isolation_guard" "隔离端口与生产快照" "SKIP" "hub=127.0.0.1:$HUB_PORT pg=127.0.0.1:$PG_PORT 无 systemd 已按 --allow-no-systemd 豁免（$PRE_PROD_RAW）"
else
  record_check "prod_isolation_guard" "隔离端口与生产快照" "UNVERIFIED" "无法读取有效生产 personad.service 状态：$PRE_PROD_RAW（正式验收禁止跳过）"
fi

# ---------- 步骤 2：二进制与源码完整 commit 强绑定（R2-06） ----------
REPO_COMMIT=$(git -C "$REPO_ROOT" rev-parse --verify HEAD 2>/dev/null || echo "")
if ! [[ "$REPO_COMMIT" =~ ^[0-9a-f]{40}$ ]]; then
  record_check "binary_and_source_identity" "二进制与源码版本绑定" "FAIL" "无法从 $REPO_ROOT 解析 40 位 HEAD commit"
  print_report
  exit 1
fi
REPO_SHORT="${REPO_COMMIT:0:10}"

if [ -n "$BINARY" ]; then
  if [ ! -x "$BINARY" ]; then
    record_check "binary_and_source_identity" "二进制与源码版本绑定" "FAIL" "指定二进制不存在或不可执行：$BINARY"
    print_report
    exit 1
  fi
  BIN_PATH="$(cd "$(dirname "$BINARY")" && pwd)/$(basename "$BINARY")"
  [ -n "$BUILD_MANIFEST" ] || BUILD_MANIFEST="$(dirname "$BIN_PATH")/BUILD_MANIFEST.json"
  if [ ! -f "$BUILD_MANIFEST" ]; then
    record_check "binary_and_source_identity" "二进制与源码版本绑定" "FAIL" "外部二进制缺少必需的 BUILD_MANIFEST.json：$BUILD_MANIFEST"
    print_report
    exit 1
  fi
else
  mkdir -p "$WORK/bin"
  BIN_PATH="$WORK/bin/personad"
  BUILD_MANIFEST="$WORK/bin/BUILD_MANIFEST.json"
  E2E_BUILD=$(date -u +%Y%m%d%H%M)
  E2E_VER="${REPO_SHORT}-fork-e2e-${E2E_BUILD}"
  build_rc=0
  set +e
  (
    cd "$REPO_ROOT/server" || exit 1
    run_isolated_go "" go generate ./internal/runtimepkg || exit 1
    run_isolated_go "" env CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
      -ldflags "-s -w -X main.version=$E2E_VER -X main.channel=release -X main.build=$E2E_BUILD -X main.commit=$REPO_COMMIT -X main.updateURL=" \
      -o "$BIN_PATH" ./cmd/personad || exit 1
  ) >"$WORK/build.log" 2>&1
  build_rc=$?
  set -e
  if [ "$build_rc" -ne 0 ]; then
    record_check "binary_and_source_identity" "二进制与源码版本绑定" "FAIL" "编译失败(rc=$build_rc)，见 $WORK/build.log"
    tail -n 30 "$WORK/build.log" >&2 || true
    print_report
    exit 1
  fi
  built_sha=$(sha256sum "$BIN_PATH" | awk '{print $1}')
  python3 - "$BUILD_MANIFEST" "$E2E_VER" "$E2E_BUILD" "$REPO_COMMIT" "$built_sha" <<'PY'
import json, pathlib, sys
m = {
    "format_version": 1,
    "version": sys.argv[2],
    "build": sys.argv[3],
    "commit": sys.argv[4],
    "binary_sha256": sys.argv[5],
}
pathlib.Path(sys.argv[1]).write_text(json.dumps(m, indent=2) + "\n", encoding="utf-8")
PY
fi

EXPECTED_VER=$("$BIN_PATH" --version 2>/dev/null | head -n 1 || true)
BIN_SHA=$(sha256sum "$BIN_PATH" | awk '{print $1}')
if [ -z "$EXPECTED_VER" ]; then
  record_check "binary_and_source_identity" "二进制与源码版本绑定" "FAIL" "$BIN_PATH --version 返回空"
  print_report
  exit 1
fi

# 无论是否跳过 Go 契约，一律强校验 BUILD_MANIFEST.json 的 format_version、SHA256、version、40位 commit
manifest_err=""
if ! manifest_err=$(python3 - "$BUILD_MANIFEST" "$BIN_SHA" "$EXPECTED_VER" "$REPO_COMMIT" 2>&1 <<'PY'
import json, pathlib, sys
m = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
bin_sha, got_ver, repo_commit = sys.argv[2], sys.argv[3], sys.argv[4]
if m.get("format_version") != 1:
    sys.exit("unsupported BUILD_MANIFEST format_version")
if m.get("binary_sha256") != bin_sha:
    sys.exit("BUILD_MANIFEST binary_sha256 mismatch")
if m.get("version") != got_ver:
    sys.exit("BUILD_MANIFEST version mismatch")
if m.get("commit") != repo_commit:
    sys.exit(f"BUILD_MANIFEST commit {m.get('commit')} != repo HEAD {repo_commit}")
PY
); then
  record_check "binary_and_source_identity" "二进制与源码版本绑定" "FAIL" "BUILD_MANIFEST 校验失败：$manifest_err"
  print_report
  exit 1
fi
record_check "binary_and_source_identity" "二进制与源码版本绑定" "PASS" "version=$EXPECTED_VER sha256=${BIN_SHA:0:12} commit=$REPO_SHORT manifest=verified"

# ---------- 步骤 3：启动完全隔离的临时 Postgres（双库：hub 库 + gotest 库） ----------
PG_PASS=$(python3 -c 'import secrets;print(secrets.token_hex(16))')
PG_DSN=""
PG_GOTEST_DSN=""

find_local_pg_bin() {
  local d
  for d in /usr/lib/postgresql/*/bin; do
    if [ -x "$d/initdb" ] && [ -x "$d/postgres" ] && [ -x "$d/pg_ctl" ] && [ -x "$d/pg_isready" ]; then
      echo "$d"
      return 0
    fi
  done
  return 1
}

start_isolated_postgres() {
  local local_bin
  if local_bin=$(find_local_pg_bin); then
    PG_MODE="local"
    PG_BIN="$local_bin"
    PG_DATA="$WORK/pgdata"
    mkdir -p "$PG_DATA" "$WORK/pgsock"
    chmod 700 "$PG_DATA" "$WORK/pgsock"
    printf '%s\n' "$PG_PASS" > "$WORK/pgpass"
    chmod 600 "$WORK/pgpass"
    "$PG_BIN/initdb" -D "$PG_DATA" -U persona --auth=scram-sha-256 --pwfile="$WORK/pgpass" --encoding=UTF8 --locale=C \
      >"$WORK/pg-init.log" 2>&1 || return 1
    rm -f "$WORK/pgpass"
    "$PG_BIN/pg_ctl" -D "$PG_DATA" -l "$WORK/pg.log" \
      -o "-h 127.0.0.1 -p $PG_PORT -k $WORK/pgsock -c fsync=off -c synchronous_commit=off -c full_page_writes=off" \
      start >/dev/null 2>&1 || return 1
    PG_PID=$(head -n 1 "$PG_DATA/postmaster.pid" 2>/dev/null || true)
    for _ in $(seq 1 40); do
      if "$PG_BIN/pg_isready" -h 127.0.0.1 -p "$PG_PORT" -U persona -d postgres >/dev/null 2>&1; then
        PGPASSWORD="$PG_PASS" "$PG_BIN/psql" -h 127.0.0.1 -p "$PG_PORT" -U persona -d postgres \
          -v ON_ERROR_STOP=1 -c "CREATE DATABASE persona_e2e;" -c "CREATE DATABASE persona_e2e_gotest;" >/dev/null 2>&1 || return 1
        PG_DSN="postgres://persona:${PG_PASS}@127.0.0.1:${PG_PORT}/persona_e2e?sslmode=disable"
        PG_GOTEST_DSN="postgres://persona:${PG_PASS}@127.0.0.1:${PG_PORT}/persona_e2e_gotest?sslmode=disable"
        return 0
      fi
      sleep 0.25
    done
    return 1
  fi

  if docker ps >/dev/null 2>&1; then
    DOCKER_CMD=(docker)
  elif sudo -n docker ps >/dev/null 2>&1; then
    DOCKER_CMD=(sudo -n docker)
  else
    return 1
  fi
  PG_MODE="docker"
  PG_CONTAINER="persona-fork-e2e-$$-$(date +%s)"
  "${DOCKER_CMD[@]}" run -d --rm --name "$PG_CONTAINER" \
    --tmpfs /var/lib/postgresql \
    -e POSTGRES_USER=persona \
    -e "POSTGRES_PASSWORD=$PG_PASS" \
    -e POSTGRES_DB=persona_e2e \
    -p "127.0.0.1:${PG_PORT}:5432" \
    postgres:18-alpine \
    -c fsync=off -c synchronous_commit=off -c full_page_writes=off >/dev/null 2>&1 || return 1
  for _ in $(seq 1 60); do
    if "${DOCKER_CMD[@]}" exec "$PG_CONTAINER" pg_isready -h 127.0.0.1 -U persona -d persona_e2e >/dev/null 2>&1; then
      "${DOCKER_CMD[@]}" exec "$PG_CONTAINER" psql -U persona -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE persona_e2e_gotest;" >/dev/null 2>&1 || return 1
      PG_DSN="postgres://persona:${PG_PASS}@127.0.0.1:${PG_PORT}/persona_e2e?sslmode=disable"
      PG_GOTEST_DSN="postgres://persona:${PG_PASS}@127.0.0.1:${PG_PORT}/persona_e2e_gotest?sslmode=disable"
      return 0
    fi
    sleep 0.5
  done
  return 1
}

if start_isolated_postgres; then
  record_check "isolated_postgres" "启动隔离临时 Postgres" "PASS" "mode=$PG_MODE listen=127.0.0.1:$PG_PORT dbs=persona_e2e,persona_e2e_gotest"
else
  record_check "isolated_postgres" "启动隔离临时 Postgres" "FAIL" "无法启动临时 Postgres（mode=${PG_MODE:-none}）"
  [ -f "$WORK/pg.log" ] && tail -n 20 "$WORK/pg.log" >&2 || true
  print_report
  exit 1
fi

# ---------- 步骤 4：写入隔离 hub.json 与脱敏 manager.json ----------
E2E_TOKEN=$(python3 -c 'import secrets;print(secrets.token_hex(32))')
HUB_BASE="http://127.0.0.1:${HUB_PORT}"

python3 - "$E2E_PH/hub.json" "127.0.0.1:${HUB_PORT}" "$HUB_BASE" "$E2E_TOKEN" "$PG_DSN" <<'PY'
import json, os, pathlib, sys
cfg = {
    "listen": sys.argv[2],
    "public_url": sys.argv[3],
    "token": sys.argv[4],
    "name": "Persona Fork Isolated E2E",
    "database_url": sys.argv[5],
    "machines": [],
    "notify": {},
    "mesh": {"discovery": False},
    "public": {"advertise_lan": False, "advertise_ipv6": False},
    "node_packages": {"url": "off"},
}
p = pathlib.Path(sys.argv[1])
p.write_text(json.dumps(cfg, indent=2) + "\n", encoding="utf-8")
os.chmod(p, 0o600)
PY

sanitize_manager_config "$SOURCE_MANAGER_JSON" "$E2E_PH/managers/assistant/manager.json" "$USE_PROD_CONFIG"

if python3 - "$E2E_PH/managers/assistant/manager.json" <<'PY'
import json, os, re, stat, sys
p = sys.argv[1]
assert stat.S_IMODE(os.stat(p).st_mode) == 0o600, "manager.json mode != 0600"
raw_text = open(p, "r", encoding="utf-8").read()
d = json.loads(raw_text)
assert d.get("machines") == [], "machines not empty"
assert "database_url" not in d and "database_name" not in d, "db fields leaked"
assert (d.get("inbox") or {}).get("agent", {}).get("enabled") is False, "inbox agent enabled"
rules = ((d.get("assistant") or {}).get("command_gate") or {}).get("rules")
assert isinstance(rules, list) and len(rules) >= 1, "command_gate rules missing"
for bad in ("devbox2", "postgres://"):
    assert bad not in raw_text, f"production string leaked: {bad}"
assert not re.search(r"\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3})\b", raw_text), "private IPv4 leaked"
PY
then
  src_desc="builtin-default"
  [ "$USE_PROD_CONFIG" = 1 ] && [ -f "$SOURCE_MANAGER_JSON" ] && src_desc="sanitized-from-prod"
  record_check "sanitized_manager_config" "脱敏配置隔离校验" "PASS" "source=$src_desc mode=0600 machines=[] rules>=1"
else
  record_check "sanitized_manager_config" "脱敏配置隔离校验" "FAIL" "脱敏后 manager.json 校验未通过"
  print_report
  exit 1
fi

# ---------- 步骤 5：启动隔离 personad hub ----------
env -i \
  PATH="$(dirname "$BIN_PATH"):$PATH" \
  HOME="$E2E_HOME" \
  PERSONA_HOME="$E2E_PH" \
  TMPDIR="$E2E_TMP" \
  LANG="en_US.UTF-8" \
  LC_ALL="C" \
  PERSONA_LOCAL_NODE="0" \
  PERSONA_HUB_EDGE="0" \
  PERSONA_SPLIT_PROGRAMS="0" \
  setsid "$BIN_PATH" hub >"$WORK/hub.log" 2>&1 &
HUB_PID=$!

printf 'Authorization: Bearer %s\n' "$E2E_TOKEN" > "$WORK/auth.hdr"
chmod 600 "$WORK/auth.hdr"

e2e_http() {
  local method=$1 path=$2 code_file=$3 body_file=$4 payload=${5:-} auth=${6:-1}
  local args=(-sS --noproxy '*' -m 10 -X "$method" -o "$body_file" -w '%{http_code}')
  if [ "$auth" = 1 ]; then
    args+=(-H "@$WORK/auth.hdr")
  fi
  if [ -n "$payload" ]; then
    args+=(-H 'Content-Type: application/json' --data-binary "$payload")
  fi
  local code
  code=$(curl "${args[@]}" "${HUB_BASE}${path}" 2>/dev/null || echo "000")
  printf '%s' "$code" > "$code_file"
}

HEALTH_OK=0
HEALTH_CODE="000"
HEALTH_VER=""
for _ in $(seq 1 80); do
  kill -0 "$HUB_PID" 2>/dev/null || break
  e2e_http GET "/api/v1/health" "$WORK/health.code" "$WORK/health.body" "" 0
  HEALTH_CODE=$(cat "$WORK/health.code")
  if [ "$HEALTH_CODE" = "200" ]; then
    HEALTH_VER=$(python3 -c 'import json,sys;d=json.load(open(sys.argv[1]));print(d.get("version",""))' "$WORK/health.body" 2>/dev/null || true)
    if [ -n "$HEALTH_VER" ]; then
      HEALTH_OK=1
      break
    fi
  fi
  sleep 0.25
done

MGR_ONLINE=0
if [ "$HEALTH_OK" = 1 ]; then
  for _ in $(seq 1 80); do
    e2e_http GET "/api/v1/managers" "$WORK/mgr.code" "$WORK/mgr.body" "" 1
    if [ "$(cat "$WORK/mgr.code")" = "200" ] && \
       python3 -c 'import json,sys
d=json.load(open(sys.argv[1]))
ms=d.get("managers", d) if isinstance(d, dict) else d
sys.exit(0 if any(x.get("id")=="assistant" and x.get("online") for x in ms) else 1)' "$WORK/mgr.body" 2>/dev/null; then
      MGR_ONLINE=1
      break
    fi
    sleep 0.25
  done
fi

if [ "$HEALTH_OK" = 1 ] && [ "$HEALTH_CODE" = "200" ] && [ "$HEALTH_VER" = "$EXPECTED_VER" ] && [ "$MGR_ONLINE" = 1 ]; then
  record_check "health_and_version" "健康探活与版本校验" "PASS" "http=$HEALTH_CODE version=$HEALTH_VER assistant=online"
else
  record_check "health_and_version" "健康探活与版本校验" "FAIL" "http=$HEALTH_CODE got_ver=${HEALTH_VER:-empty} want=$EXPECTED_VER mgr_online=$MGR_ONLINE"
  tail -n 30 "$WORK/hub.log" >&2 || true
fi

# ---------- 步骤 6：分开核验初始状态与配置后自动更新开关 ----------
read_json_bool() {
  python3 -c 'import json,sys;v=json.load(open(sys.argv[1])).get(sys.argv[2]);print("true" if v is True else ("false" if v is False else "missing"))' "$1" "$2" 2>/dev/null || echo "error"
}

if [ "$HEALTH_OK" = 1 ] && [ "$MGR_ONLINE" = 1 ]; then
  e2e_http GET "/api/v1/hub/update" "$WORK/hubupd0.code" "$WORK/hubupd0.body" "" 1
  hub0_code=$(cat "$WORK/hubupd0.code")
  hub0_auto=$(read_json_bool "$WORK/hubupd0.body" "auto")

  e2e_http PUT "/api/v1/hub/update/settings" "$WORK/hubupd_put.code" "$WORK/hubupd_put.body" '{"auto":false}' 1
  hub_put_code=$(cat "$WORK/hubupd_put.code")

  e2e_http GET "/api/v1/hub/update" "$WORK/hubupd1.code" "$WORK/hubupd1.body" "" 1
  hub1_code=$(cat "$WORK/hubupd1.code")
  hub1_auto=$(read_json_bool "$WORK/hubupd1.body" "auto")

  if [ "$hub0_code" = "200" ] && [ "$hub0_auto" = "false" ] && \
     [ "$hub_put_code" = "200" ] && [ "$hub1_code" = "200" ] && [ "$hub1_auto" = "false" ]; then
    record_check "hub_update_auto_off" "Hub 自动更新关闭校验" "PASS" "initial_get=false(http=$hub0_code) put_http=$hub_put_code readback=false(http=$hub1_code)"
  else
    record_check "hub_update_auto_off" "Hub 自动更新关闭校验" "FAIL" "initial=$hub0_auto(http=$hub0_code) put_http=$hub_put_code readback=$hub1_auto(http=$hub1_code)"
  fi

  e2e_http GET "/api/v1/extensions/-/upgrades" "$WORK/ext0.code" "$WORK/ext0.body" "" 1
  ext0_code=$(cat "$WORK/ext0.code")
  ext0_auto=$(read_json_bool "$WORK/ext0.body" "auto")

  e2e_http PUT "/api/v1/extensions/-/upgrades" "$WORK/ext_put.code" "$WORK/ext_put.body" '{"auto":false}' 1
  ext_put_code=$(cat "$WORK/ext_put.code")

  e2e_http GET "/api/v1/extensions/-/upgrades" "$WORK/ext1.code" "$WORK/ext1.body" "" 1
  ext1_code=$(cat "$WORK/ext1.code")
  ext1_auto=$(read_json_bool "$WORK/ext1.body" "auto")

  if [ "$ext0_code" = "200" ] && [ "$ext_put_code" = "200" ] && [ "$ext1_code" = "200" ] && [ "$ext1_auto" = "false" ]; then
    record_check "ext_upgrades_auto_off" "扩展自动升级关闭校验" "PASS" "blank_db_initial=$ext0_auto -> put_http=$ext_put_code -> readback=false(http=$ext1_code)"
  else
    record_check "ext_upgrades_auto_off" "扩展自动升级关闭校验" "FAIL" "initial=$ext0_auto(http=$ext0_code) put_http=$ext_put_code readback=$ext1_auto(http=$ext1_code)"
  fi
else
  record_check "hub_update_auto_off" "Hub 自动更新关闭校验" "FAIL" "隔离 hub 未就绪"
  record_check "ext_upgrades_auto_off" "扩展自动升级关闭校验" "FAIL" "隔离 hub 未就绪"
fi

# ---------- 步骤 7：显式逐项业务契约 + 隔离 Go 环境 + 集合精确比对（R2-07 & R2-08） ----------
# 参数：check_id display_name pkg_list(空格分隔) pattern required_on_baseline(1|0) use_race(1|0)
run_go_contract() {
  local cid=$1 cname=$2 pkg_spec=$3 pattern=$4 req_base=$5 use_race=$6
  local -a pkgs=()
  read -r -a pkgs <<<"$pkg_spec"

  local expected_file="$WORK/go-exp-${cid}.txt"
  local json_file="$WORK/go-json-${cid}.jsonl"
  : >"$expected_file"
  : >"$json_file"

  local p idx=0 total_matched=0
  local -a missing_pkgs=()
  for p in "${pkgs[@]}"; do
    idx=$((idx + 1))
    local list_file="$WORK/go-list-${cid}-${idx}.txt"
    set +e
    (
      cd "$REPO_ROOT/server" || exit 1
      run_isolated_go "$PG_GOTEST_DSN" go test -list "$pattern" "$p"
    ) >"$list_file" 2>&1
    local list_rc=$?
    set -e

    if [ "$list_rc" -ne 0 ]; then
      record_check "$cid" "$cname" "FAIL" "go test -list 失败 ($p): $(tail -n 3 "$list_file" | tr '\n' ' ')"
      return 0
    fi

    local pkg_matched=0
    local tname
    while IFS= read -r tname; do
      [ -n "$tname" ] || continue
      printf '%s\t%s\n' "$p" "$tname" >>"$expected_file"
      pkg_matched=$((pkg_matched + 1))
    done < <(grep -E '^Test' "$list_file" | sort -u || true)
    total_matched=$((total_matched + pkg_matched))
    if [ "$pkg_matched" -eq 0 ]; then
      missing_pkgs+=("$p")
    fi
  done

  if [ "$total_matched" -eq 0 ] || [ "${#missing_pkgs[@]}" -gt 0 ]; then
    if [ "$req_base" = 1 ] || [ "$STRICT_CONTRACTS" = 1 ]; then
      record_check "$cid" "$cname" "FAIL" "包 ${missing_pkgs[*]:-$pkg_spec} 中未找到目标业务测试 ($pattern)"
    else
      record_check "$cid" "$cname" "BASELINE-SKIP" "当前基线尚未合入对应测试 ($pkg_spec / $pattern；合入后加 --strict-contracts 强验)"
    fi
    return 0
  fi

  local test_rc=0
  idx=0
  for p in "${pkgs[@]}"; do
    idx=$((idx + 1))
    local pkg_json="$WORK/go-json-${cid}-${idx}.jsonl"
    local args=(test -json -count=1 -timeout 180s)
    [ "$use_race" = 1 ] && args+=(-race)
    args+=("$p" -run "$pattern")

    local rc_one=0
    set +e
    (
      cd "$REPO_ROOT/server" || exit 1
      run_isolated_go "$PG_GOTEST_DSN" go "${args[@]}"
    ) >"$pkg_json" 2>&1
    rc_one=$?
    set -e
    [ "$rc_one" -ne 0 ] && test_rc=$rc_one

    python3 - "$p" "$pkg_json" >>"$json_file" <<'PY'
import json, sys
pkg_label, path = sys.argv[1], sys.argv[2]
for line in open(path, "r", encoding="utf-8", errors="replace"):
    line = line.strip()
    if not line.startswith("{"):
        continue
    try:
        ev = json.loads(line)
    except Exception:
        continue
    ev["_pkg_label"] = pkg_label
    print(json.dumps(ev, ensure_ascii=False))
PY
  done

  # 严格核对：每个包内顶层通过集合 == 枚举集合，且所有顶层与子测试 fail=0 且 skip=0（R2-07）
  local parsed
  parsed=$(python3 - "$expected_file" "$json_file" <<'PY'
import json, sys
expected = set()
for raw in open(sys.argv[1], "r", encoding="utf-8"):
    raw = raw.strip()
    if not raw or "\t" not in raw:
        continue
    pkg, name = raw.split("\t", 1)
    expected.add(f"{pkg}::{name}")

top_pass, top_fail, top_skip = set(), set(), set()
sub_pass, sub_fail, sub_skip = set(), set(), set()

for line in open(sys.argv[2], "r", encoding="utf-8", errors="replace"):
    line = line.strip()
    if not line.startswith("{"):
        continue
    try:
        ev = json.loads(line)
    except Exception:
        continue
    t = ev.get("Test")
    if not t:
        continue
    pkg = ev.get("_pkg_label", "")
    key = f"{pkg}::{t}"
    act = ev.get("Action")
    is_sub = "/" in t
    if act == "pass":
        (sub_pass if is_sub else top_pass).add(key)
    elif act == "fail":
        (sub_fail if is_sub else top_fail).add(key)
    elif act == "skip":
        (sub_skip if is_sub else top_skip).add(key)

missing = sorted(expected - top_pass)
all_fail = sorted(top_fail | sub_fail)
all_skip = sorted(top_skip | sub_skip)
ok = (len(expected) >= 1 and top_pass == expected and not all_fail and not all_skip)
print(
    f"{1 if ok else 0} {len(expected)} {len(top_pass)} {len(sub_pass)} "
    f"{len(all_fail)} {len(all_skip)} "
    f"missing={','.join(missing[:3]) or '-'} fail={','.join(all_fail[:3]) or '-'} skip={','.join(all_skip[:3]) or '-'}"
)
PY
)
  local ok n_exp n_top n_sub n_fail n_skip extra
  read -r ok n_exp n_top n_sub n_fail n_skip extra <<<"$parsed"

  if [ "$test_rc" -eq 0 ] && [ "$ok" = 1 ]; then
    local mode_tag="go-test"
    [ "$use_race" = 1 ] && mode_tag="go-test-race"
    record_check "$cid" "$cname" "PASS" "$mode_tag pkg=$pkg_spec top=$n_top/$n_exp sub=$n_sub fail=0 skip=0"
  else
    record_check "$cid" "$cname" "FAIL" "pkg=$pkg_spec rc=$test_rc top=$n_top/$n_exp sub=$n_sub fail=$n_fail skip=$n_skip $extra"
  fi
}

if [ "$SKIP_GO_CONTRACTS" = 1 ]; then
  record_check "go_contracts" "Go 业务契约验证" "SKIP" "已指定 --skip-go-contracts（非严格模式）"
else
  # 基线必跑契约（排除依赖宿主机 curl>=7.76 的 MCP 夹具子测试，保证 0 skip）
  run_go_contract "baseline_node_command_gate" "基线命令闸门与飞书闸门" "./internal/node" "^(TestCommandGateRules|TestLarkCLIGate)" 1 0
  run_go_contract "baseline_assistant_decisions" "基线外部决策与重复问询" "./internal/assistant" "^(TestOutsideDecision|TestAskUserRefusesDuplicateQuestionText)" 1 0
  run_go_contract "baseline_selfcheck" "基线自检模块" "./internal/assistant/selfcheck" "^Test" 1 0

  # Stream A 独立业务契约（按职责拆项，逐项核验顶层集合与子测试零 skip）
  run_go_contract "stream_a_feishu_allowlist" "飞书白名单群放行与真人私聊拦截" "./internal/node" "^Test.*(FeishuAllow|LarkAllowTarget|AllowTarget)" 0 1
  run_go_contract "stream_a_which_ol_readonly" "which ol 只读探测零误杀" "./internal/node" "^Test.*(RelaxAmbiguous|AmbiguousScript|WhichOl|ReadonlyProbe)" 0 1
  run_go_contract "stream_a_approval_card_preview" "审批卡剥离协议标签与正文平铺" "./internal/node" "^Test.*(MessagePreview|StripPersona|ApprovalPreview)" 0 1
  run_go_contract "stream_a_lark_self_dm" "验证通过的飞书私发本人免确认" "./internal/node" "^Test.*(LarkSelfDM|SelfDM)" 0 1
  run_go_contract "stream_a_todo_complete_optin" "todo_complete 免确认开关与删除红线" "./internal/assistant ./internal/assistant/autonomy" "^Test(OwnConfigAndSettingsBranchPermissionAndMirrorExcludeInternal|AutoApproveTodoComplete|EvaluateAutoApproveTodoComplete)" 0 1

  # Stream B 独立业务契约（跨 assistant + askround + selfcheck + node 完整覆盖）
  run_go_contract "stream_b_verbal_decided_30140" "口头拍板已拍板执行中(#30140)" "./internal/assistant ./internal/assistant/askround" "^Test.*(OralOutside|VerbalDecided|DecidedExecuting|OralDecision|OutsideDecision.*Decided)" 0 1
  run_go_contract "stream_b_ask_todo_expiry_dedup" "ask_user 超时过期与去重(#30140)" "./internal/assistant/askround" "^TestLifecycle" 0 1
  run_go_contract "stream_b_question_guard" "卡片问句原地保活与分类矩阵" "./internal/assistant ./internal/assistant/askround" "^Test.*(QuestionGuard|ClassifyCardReply|PreserveQuestionReplies|PreservedQuestion)" 0 1
  run_go_contract "stream_b_branch_ask_user" "分支 ask_user 防骚扰路由" "./internal/assistant" "^Test.*(BranchAskUser)" 0 1
  run_go_contract "stream_b_memory_md_bloat" "MEMORY.md 24KiB 膨胀监控与只读审计" "./internal/assistant/selfcheck ./internal/node" "^Test(AuditMemory|ProbeLocalMemory|AssistantMemoryAudit)" 0 1
fi

# ---------- 步骤 8：显式停止隔离资源并核验零残留 + 复核生产服务零扰动 ----------
if stop_isolated_resources; then
  record_check "isolated_resources_cleaned" "隔离进程与临时库回收" "PASS" "隔离 hub 进程组与临时 Postgres($PG_MODE) 均已确认退出"
else
  record_check "isolated_resources_cleaned" "隔离进程与临时库回收" "FAIL" "存在残留或无法核验：${CLEANUP_ERRORS[*]}"
fi

POST_PROD_RAW=$(read_prod_state)
POST_PROD_KIND=$(awk '{print $1}' <<<"$POST_PROD_RAW")
POST_PID=$(awk '{print $2}' <<<"$POST_PROD_RAW")
POST_RESTARTS=$(awk '{print $3}' <<<"$POST_PROD_RAW")

if [ "$PRE_PROD_KIND" = "OK" ] && [ "$POST_PROD_KIND" = "OK" ]; then
  if [ "$PRE_PID" = "$POST_PID" ] && [ "$PRE_RESTARTS" = "$POST_RESTARTS" ]; then
    record_check "prod_service_untouched" "现网 personad 零扰动" "PASS" "MainPID=$POST_PID NRestarts=$POST_RESTARTS（全程未变）"
  else
    record_check "prod_service_untouched" "现网 personad 零扰动" "FAIL" "现网状态变化：before($PRE_PID,$PRE_RESTARTS) -> after($POST_PID,$POST_RESTARTS)"
  fi
elif [ "$ALLOW_NO_SYSTEMD" = 1 ]; then
  record_check "prod_service_untouched" "现网 personad 零扰动" "SKIP" "无 systemd 已按 --allow-no-systemd 豁免"
else
  record_check "prod_service_untouched" "现网 personad 零扰动" "UNVERIFIED" "缺少有效生产状态证据：pre=($PRE_PROD_RAW) post=($POST_PROD_RAW)"
fi

print_report
[ "$FAIL_COUNT" -eq 0 ]
