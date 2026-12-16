#!/usr/bin/env bash
# ==============================================================================
# scripts/test_fork_scripts.sh
# 针对 deploy/persona-fork-deploy.sh 与 scripts/fork-isolated-e2e.sh 的全隔离自动化测试
#
# 覆盖范围：
#   1. bash -n 语法检查 + shellcheck（如本机已安装）+ umask 077 基线
#   2. 参数解析与互斥护栏（含 --strict-contracts 与 --skip-go-contracts 互斥）
#   3. Fork 远端 URL 白名单 Fail-Closed（含精确阶段断言）
#   4. 严格手动触发闸门（无 --confirm-manual / BOTMUX_AUTO / CRON_RUNNING 必拒）
#   5. 全隔离替身状态机与二次故障测试（绝不触碰现网）：
#      - dry-run 正常通过 (rc=0) 与 DB 不可达阻断 (rc=1)
#      - deploy 含非业务库 postgres 结尾正常通过并生成版本化快照 (C-D03/C-D05)
#      - 停服命令与状态查询同时失败 -> 禁止进入快照/DB 操作 (R2-01)
#      - 备份阶段 pg_dump 失败 -> 重启旧服、清理未完成快照
#      - 切换阶段远端替换失败 -> 完整回滚并核验本地/远端/网页/DB 全部恢复
#      - 健康接口返回 HTTP 503 但带有效 JSON -> verify_live 拒绝 (R2-12)
#      - 严格单调超时窗口：最后一次查询超截止时间 -> verify_live 拒绝 (R2-09)
#      - 新版本健康失败 -> 回滚恢复旧版本；若回滚后验活再失败 -> 强制再次停服并确认停稳 (R2-02)
#      - 回滚阶段 pg_restore 失败 -> 错误后不启动服务、保持停服、绝不报回滚成功 (C-D01)
#      - 备份阶段 SIGTERM -> 精确返回 rc=143、恢复旧服并清理未完成快照 (R2-14)
#      - deploy 与 build-only 并发操作同一 worktree -> 排他锁拒跑 (R2-04)
#      - 快照篡改/缺 web.tgz/SHA256SUMS 缺条目/MANIFEST 与 dbs_backed 不一致 -> 停服前全拒 (R2-03)
#      - 手工 --rollback 成功（建 pre-rollback、保留未知库）、目标失败回退 pre-rollback、双重失败确认停服 (C-D07/R2-02)
#   6. E2E 脱敏、外部二进制缺 manifest 拒跑 (R2-06)、隔离 Go 环境校验 (R2-08)、
#      Docker 清理查询失败校验 (R2-10)、多级子进程树正常 EXIT 与 SIGTERM 清理 (C-E01)
#   7. 有效生产 personad.service MainPID/NRestarts 全程未变核验
# ==============================================================================
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
DEPLOY_SCRIPT="$REPO_ROOT/deploy/persona-fork-deploy.sh"
E2E_SCRIPT="$REPO_ROOT/scripts/fork-isolated-e2e.sh"

TMP_ROOT=$(mktemp -d /tmp/persona-fork-tests-XXXXXX)
chmod 700 "$TMP_ROOT"
cleanup() {
  rm -rf -- "$TMP_ROOT"
}
trap cleanup EXIT INT TERM HUP

PASS=0
FAIL=0
SKIP=0

pass() {
  PASS=$((PASS + 1))
  printf '[PASS] %s\n' "$1"
}

fail() {
  FAIL=$((FAIL + 1))
  printf '[FAIL] %s: %s\n' "$1" "$2" >&2
}

skip() {
  SKIP=$((SKIP + 1))
  printf '[SKIP] %s: %s\n' "$1" "$2"
}

assert_rc() {
  local name=$1 want_rc=$2 got_rc=$3 detail=${4:-}
  if [ "$got_rc" -eq "$want_rc" ]; then
    pass "$name (rc=$got_rc)"
  else
    fail "$name" "期望 rc=$want_rc，实际 rc=$got_rc ${detail:+| $detail}"
  fi
}

make_dummy_repo() {
  local dir=$1 fetch_url=$2 push_url=${3:-}
  mkdir -p "$dir"
  git -C "$dir" init -q -b von/main
  git -C "$dir" config user.email "test@example.com"
  git -C "$dir" config user.name "Test"
  echo "v1" > "$dir/README.md"
  git -C "$dir" add README.md
  git -C "$dir" commit -q -m "base commit"
  git -C "$dir" remote add origin "$fetch_url"
  if [ -n "$push_url" ]; then
    git -C "$dir" remote set-url --push origin "$push_url"
  fi
}

run_capture() {
  local out_file=$1
  shift
  set +e
  "$@" >"$out_file" 2>&1 </dev/null
  local rc=$?
  set -e
  return "$rc"
}

read_prod_state() {
  if ! command -v systemctl >/dev/null 2>&1; then
    echo "ERR systemctl_missing"
    return 0
  fi
  local out rc=0
  set +e
  out=$(systemctl --user show personad.service -p MainPID -p NRestarts 2>/dev/null)
  rc=$?
  set -e
  if [ "$rc" -ne 0 ] || [ -z "$out" ]; then
    echo "ERR systemctl_failed"
    return 0
  fi
  local pid restarts
  pid=$(awk -F= '$1=="MainPID"{print $2}' <<<"$out")
  restarts=$(awk -F= '$1=="NRestarts"{print $2}' <<<"$out")
  if ! [[ "$pid" =~ ^[0-9]+$ ]] || [ "$pid" -le 0 ] || ! [[ "$restarts" =~ ^[0-9]+$ ]]; then
    echo "ERR invalid($pid,$restarts)"
    return 0
  fi
  echo "OK $pid $restarts"
}

PRE_PROD=$(read_prod_state)

echo "=== 1. 语法与静态安全检查 ==="
for f in "$DEPLOY_SCRIPT" "$E2E_SCRIPT" "$SCRIPT_DIR/test_fork_scripts.sh"; do
  if bash -n "$f"; then
    pass "bash -n $(basename "$f")"
  else
    fail "bash -n $(basename "$f")" "语法错误"
  fi
done

if command -v shellcheck >/dev/null 2>&1; then
  for f in "$DEPLOY_SCRIPT" "$E2E_SCRIPT" "$SCRIPT_DIR/test_fork_scripts.sh"; do
    if shellcheck -S warning "$f"; then
      pass "shellcheck $(basename "$f")"
    else
      fail "shellcheck $(basename "$f")" "存在 warning/error"
    fi
  done
else
  skip "shellcheck" "本机未安装 shellcheck"
fi

for f in "$DEPLOY_SCRIPT" "$E2E_SCRIPT"; do
  if grep -q '^umask 077$' "$f"; then
    pass "umask 077 present in $(basename "$f")"
  else
    fail "umask 077 present in $(basename "$f")" "未发现顶层 umask 077"
  fi
done

echo "=== 2. 参数解析与互斥护栏测试 ==="
rc=0; run_capture "$TMP_ROOT/help.out" "$DEPLOY_SCRIPT" --help || rc=$?
assert_rc "deploy --help" 0 "$rc"
if grep -q -- '--build-only' "$TMP_ROOT/help.out" && \
   grep -q -- '--dry-run' "$TMP_ROOT/help.out" && \
   grep -q -- '--deploy' "$TMP_ROOT/help.out" && \
   grep -q -- '--rollback' "$TMP_ROOT/help.out"; then
  pass "deploy --help documents all 4 modes"
else
  fail "deploy --help documents all 4 modes" "帮助信息缺少必要模式说明"
fi

rc=0; run_capture "$TMP_ROOT/nomode.out" "$DEPLOY_SCRIPT" || rc=$?
assert_rc "deploy without mode fails" 2 "$rc"

rc=0; run_capture "$TMP_ROOT/mutex.out" "$DEPLOY_SCRIPT" --build-only --dry-run || rc=$?
assert_rc "deploy mutually exclusive modes rejected" 2 "$rc"

rc=0; run_capture "$TMP_ROOT/skipweb.out" "$DEPLOY_SCRIPT" --deploy --skip-web --confirm-manual || rc=$?
assert_rc "deploy --skip-web rejected" 2 "$rc"

rc=0; run_capture "$TMP_ROOT/badref.out" "$DEPLOY_SCRIPT" --build-only --ref "-evil" || rc=$?
assert_rc "deploy option-injection --ref rejected" 2 "$rc"

rc=0; run_capture "$TMP_ROOT/e2e_help.out" "$E2E_SCRIPT" --help || rc=$?
assert_rc "e2e --help" 0 "$rc"

rc=0; run_capture "$TMP_ROOT/e2e_mutex.out" "$E2E_SCRIPT" --strict-contracts --skip-go-contracts || rc=$?
assert_rc "e2e --strict-contracts + --skip-go-contracts rejected (R2-07)" 2 "$rc"

echo "=== 3. Fork 远端 URL 白名单 Fail-Closed 测试 ==="
GH_SSH_USER="git"
GH_SSH_HOST="github.com"
BAD_URLS=(
  "https://github.com/nwverse/persona.git"
  "${GH_SSH_USER}@${GH_SSH_HOST}:nwverse/persona.git"
  "https://github.com/NWVERSE/persona"
  "https://evil.example.com/Lyinsun/persona.git"
  "https://github.com/nwverse/persona.git?fork=Lyinsun/persona"
  "https://github.com/Lyinsun/persona-other.git"
)
idx=0
for u in "${BAD_URLS[@]}"; do
  idx=$((idx + 1))
  rdir="$TMP_ROOT/bad-repo-$idx"
  make_dummy_repo "$rdir" "$u"
  rc=0
  run_capture "$TMP_ROOT/bad-$idx.out" "$DEPLOY_SCRIPT" --build-only --no-fetch \
    --repo "$rdir" --state-dir "$TMP_ROOT/state-bad-$idx" || rc=$?
  assert_rc "reject non-fork URL #$idx ($u)" 3 "$rc" "$(cat "$TMP_ROOT/bad-$idx.out")"
done

rdir="$TMP_ROOT/bad-push-repo"
make_dummy_repo "$rdir" "https://github.com/Lyinsun/persona.git" "https://github.com/nwverse/persona.git"
rc=0
run_capture "$TMP_ROOT/bad-push.out" "$DEPLOY_SCRIPT" --build-only --no-fetch \
  --repo "$rdir" --state-dir "$TMP_ROOT/state-bad-push" || rc=$?
assert_rc "reject tampered push URL (nwverse/persona)" 3 "$rc" "$(cat "$TMP_ROOT/bad-push.out")"

GOOD_URLS=(
  "https://github.com/Lyinsun/persona.git"
  "${GH_SSH_USER}@${GH_SSH_HOST}:Lyinsun/persona.git"
  "ssh://${GH_SSH_USER}@${GH_SSH_HOST}/Lyinsun/persona.git"
)
idx=0
for u in "${GOOD_URLS[@]}"; do
  idx=$((idx + 1))
  rdir="$TMP_ROOT/good-repo-$idx"
  make_dummy_repo "$rdir" "$u"
  rc=0
  run_capture "$TMP_ROOT/good-$idx.out" env PERSONA_TEST_FAKE_BUILD=1 "$DEPLOY_SCRIPT" \
    --build-only --no-fetch --repo "$rdir" --state-dir "$TMP_ROOT/state-good-$idx" || rc=$?
  if [ "$rc" -eq 0 ] && grep -q 'target commit=' "$TMP_ROOT/good-$idx.out" && grep -q '^BUILD_MANIFEST=' "$TMP_ROOT/good-$idx.out"; then
    pass "accept valid fork URL #$idx ($u) and produce BUILD_MANIFEST.json (rc=0)"
  else
    fail "accept valid fork URL #$idx ($u)" "rc=$rc out=$(cat "$TMP_ROOT/good-$idx.out")"
  fi
done

echo "=== 4. 手动触发闸门与自动触发拦截测试 ==="
good_repo="$TMP_ROOT/good-repo-1"

rc=0
run_capture "$TMP_ROOT/noconfirm-deploy.out" "$DEPLOY_SCRIPT" --deploy \
  --repo "$good_repo" --state-dir "$TMP_ROOT/state-nc1" || rc=$?
assert_rc "--deploy without --confirm-manual rejected" 4 "$rc" "$(cat "$TMP_ROOT/noconfirm-deploy.out")"

rc=0
run_capture "$TMP_ROOT/noconfirm-rb.out" "$DEPLOY_SCRIPT" --rollback "$TMP_ROOT/fake-bk" \
  --state-dir "$TMP_ROOT/state-nc2" || rc=$?
assert_rc "--rollback without --confirm-manual rejected" 4 "$rc" "$(cat "$TMP_ROOT/noconfirm-rb.out")"

rc=0
run_capture "$TMP_ROOT/botmux-deploy.out" env BOTMUX_AUTO=1 "$DEPLOY_SCRIPT" --deploy --confirm-manual \
  --repo "$good_repo" --state-dir "$TMP_ROOT/state-bm" || rc=$?
assert_rc "--deploy blocked when BOTMUX_AUTO=1" 4 "$rc" "$(cat "$TMP_ROOT/botmux-deploy.out")"

rc=0
run_capture "$TMP_ROOT/cron-deploy.out" env CRON_RUNNING=1 "$DEPLOY_SCRIPT" --deploy --confirm-manual \
  --repo "$good_repo" --state-dir "$TMP_ROOT/state-cron" || rc=$?
assert_rc "--deploy blocked when CRON_RUNNING=1" 4 "$rc" "$(cat "$TMP_ROOT/cron-deploy.out")"

echo "=== 5. 全隔离替身状态机与二次故障测试 ==="
setup_mock_env() {
  local name=$1
  local envdir="$TMP_ROOT/mock-$name"
  mkdir -p "$envdir/bin" "$envdir/ph/bin" "$envdir/ph/web" "$envdir/ph/managers/assistant" \
    "$envdir/d2/.persona-hub/bin" "$envdir/state" "$envdir/repo" "$envdir/logs"

  make_dummy_repo "$envdir/repo" "https://github.com/Lyinsun/persona.git"
  local base_sha
  base_sha=$(git -C "$envdir/repo" rev-parse --short=10 HEAD)
  local old_ver="${base_sha}-fork-202612150000"
  echo "v2" > "$envdir/repo/README.md"
  git -C "$envdir/repo" add README.md
  git -C "$envdir/repo" commit -q -m "feature commit"

  cat > "$envdir/ph/bin/personad" <<EOF
#!/usr/bin/env bash
if [ "\${1:-}" = "--version" ]; then echo "$old_ver"; exit 0; fi
exit 0
EOF
  chmod 755 "$envdir/ph/bin/personad"
  cp -p "$envdir/ph/bin/personad" "$envdir/d2/.persona-hub/bin/personad"
  echo "old-web-marker" > "$envdir/ph/web/index.html"
  echo '{"token":"mock-token-only"}' > "$envdir/ph/hub.json"
  chmod 600 "$envdir/ph/hub.json"
  echo '{"ok":true}' > "$envdir/ph/managers/assistant/manager.json"
  echo "active" > "$envdir/service.state"
  echo "$old_ver" > "$envdir/old.ver"
  : > "$envdir/logs/systemctl.log"
  : > "$envdir/logs/pg.log"

  # mock systemctl（支持 show ActiveState 与精准停服时刻故障/信号注入）
  cat > "$envdir/bin/systemctl" <<EOF
#!/usr/bin/env bash
echo "\$*" >> "$envdir/logs/systemctl.log"
case "\$*" in
  *"show"*)
    if [ "\${MOCK_SYSTEMCTL_SHOW_FAIL:-0}" = "1" ] || { [ "\${MOCK_SYSTEMCTL_FAIL_AT_STOP:-0}" = "1" ] && [ -f "$envdir/stop.attempted" ]; }; then
      exit 1
    fi
    if [[ "\$*" == *"personad.socket"* ]] && [ -f "$envdir/socket.state" ]; then
      st=\$(cat "$envdir/socket.state")
    else
      st=\$(cat "$envdir/service.state")
    fi
    if [ "\$st" = "active" ]; then echo "active"; else echo "inactive"; fi
    exit 0
    ;;
  *"stop"*)
    touch "$envdir/stop.attempted"
    if [ "\${MOCK_SYSTEMCTL_STOP_FAIL:-0}" = "1" ] || [ "\${MOCK_SYSTEMCTL_FAIL_AT_STOP:-0}" = "1" ]; then
      exit 1
    fi
    echo "stopped" > "$envdir/service.state"
    # 模拟停服生效但在返回阶段登记前收到 SIGTERM（R3-02）
    if [ "\${MOCK_SIGTERM_ON_FIRST_STOP:-0}" = "1" ] && [ ! -f "$envdir/stop.sig.sent" ]; then
      touch "$envdir/stop.sig.sent"
      kill -TERM "\$PPID" 2>/dev/null || true
    fi
    exit 0
    ;;
  *"start"*)
    echo "active" > "$envdir/service.state"
    exit 0
    ;;
  *"reset-failed"*)
    exit 0
    ;;
esac
EOF
  chmod 755 "$envdir/bin/systemctl"

  # mock curl（支持 HTTP 状态码、单调超时延迟与回滚后验活失败注入）
  cat > "$envdir/bin/curl" <<EOF
#!/usr/bin/env bash
url=""
out_file=""
write_fmt=""
while [ "\$#" -gt 0 ]; do
  case "\$1" in
    -o) out_file="\$2"; shift 2 ;;
    -w) write_fmt="\$2"; shift 2 ;;
    -m|-X|-H|--noproxy|--data-binary) shift 2 ;;
    http*) url="\$1"; shift ;;
    *) shift ;;
  esac
done
if [ "\$(cat "$envdir/service.state")" != "active" ]; then
  [ -n "\$write_fmt" ] && printf '\n000'
  exit 7
fi
local_v=\$("$envdir/ph/bin/personad" --version 2>/dev/null || echo "")
d2_v=\$("$envdir/d2/.persona-hub/bin/personad" --version 2>/dev/null || echo "")

# 模拟健康接口返回非 200 但 body 含有效 JSON（R2-12）
if [ "\${MOCK_HTTP_503_VALID_JSON:-0}" = "1" ] && [[ "\$url" == */api/v1/health ]] && [ "\$local_v" != "$old_ver" ]; then
  printf '{"version":"%s"}\n503' "\$local_v"
  exit 0
fi

# 模拟 machines 响应延迟超出截止时间（R2-09）
if [ "\${MOCK_MACHINES_SLOW_SEC:-0}" != "0" ] && [[ "\$url" == */api/v1/machines ]] && [ "\$local_v" != "$old_ver" ]; then
  sleep "\$MOCK_MACHINES_SLOW_SEC"
fi

# 模拟新版本健康失败，或回滚后旧版本验活也失败（R2-02）
if [ "\${MOCK_HEALTH_FAIL_NEW:-0}" = "1" ] && [ "\$local_v" != "$old_ver" ]; then
  if [ "\$out_file" = "/dev/null" ]; then printf '503'; exit 0; fi
  printf '{"version":"broken"}\n200'
  exit 0
fi
if [ "\${MOCK_HEALTH_FAIL_AFTER_RB:-0}" = "1" ] && grep -q '^rollback_pg_restore:' "$envdir/logs/pg.log" 2>/dev/null; then
  if [ "\${MOCK_SIGTERM_IN_RB_VERIFY:-0}" = "1" ] && [ ! -f "$envdir/rbverify.sig.sent" ]; then
    touch "$envdir/rbverify.sig.sent"
    # 向祖父进程（deploy 主进程，因为 curl 在命令替换子 shell 内）发 SIGTERM（R3-03）
    main_pid=\$(cat "$envdir/main.pid" 2>/dev/null || true)
    [ -n "\$main_pid" ] && kill -TERM "\$main_pid" 2>/dev/null || true
  fi
  if [ "\$out_file" = "/dev/null" ]; then printf '503'; exit 0; fi
  printf '{"version":"still-broken"}\n503'
  exit 0
fi

if [ "\$out_file" = "/dev/null" ]; then
  printf '200'
  exit 0
fi

case "\$url" in
  */api/v1/health)
    printf '{"version":"%s"}\n200' "\$local_v"
    ;;
  */api/v1/machines)
    if [ "\${MOCK_MACHINES_HTTP_500:-0}" = "1" ]; then
      printf '{"error":"down"}\n500'
      exit 0
    fi
    printf '{"machines":[{"id":"node-primary","online":true,"node_version":"%s"},{"id":"devbox2","online":true,"node_version":"%s"}]}\n200' "\$local_v" "\$d2_v"
    ;;
  */api/v1/hub/update)
    printf '{"auto":false}\n200'
    ;;
  */api/v1/extensions/-/upgrades)
    printf '{"auto":false}\n200'
    ;;
  *)
    printf '{}\n200'
    ;;
esac
EOF
  chmod 755 "$envdir/bin/curl"

  # mock pgx（dropdb/createdb/psql 主动消耗 stdin 模拟 docker exec -i，R3-01）
  cat > "$envdir/bin/pgx" <<EOF
#!/usr/bin/env bash
echo "\$*" >> "$envdir/logs/pg.log"
cmd="\${1:-}"; shift || true
if [ "\${MOCK_PG_UNREACHABLE:-0}" = "1" ]; then
  exit 1
fi
case "\$cmd" in
  psql)
    cat >/dev/null
    sql="\${*: -1}"
    if [[ "\$sql" == *"select datname from pg_database"* ]]; then
      printf 'persona\npersona_manager\n'
      [ "\${MOCK_EXTRA_DB:-0}" = "1" ] && printf 'ops_extra_db\n'
      printf 'postgres\n'
      exit 0
    elif [[ "\$sql" == *"pg_encoding_to_char"* ]]; then
      echo "UTF8|C|C"
      exit 0
    elif [[ "\$sql" == *"to_regclass"* ]]; then
      echo "t"
      exit 0
    elif [[ "\$sql" == *"from schema_migrations"* ]]; then
      printf '001\n002\n'
      exit 0
    elif [[ "\$sql" == *"alter database"* ]]; then
      echo "RENAMED:\$sql" >> "$envdir/logs/pg_rename.log"
      exit 0
    fi
    exit 0
    ;;
  pg_dump)
    cat >/dev/null
    if [ "\${MOCK_PG_DUMP_FAIL:-0}" = "1" ]; then
      exit 1
    fi
    if [ "\${MOCK_SIGTERM_IN_DUMP:-0}" = "1" ]; then
      kill -TERM "\$PPID" 2>/dev/null || true
      sleep 1
      exit 143
    fi
    echo "MOCK_PG_DUMP_PAYLOAD"
    exit 0
    ;;
  pg_restore)
    if [[ "\$*" == *"-l"* ]]; then
      if [ "\${MOCK_SWAP_TARGET_TO_SINGLE_DB_IN_VALIDATE:-0}" = "1" ] && [ -n "\${MOCK_TARGET_BK_TO_SWAP:-}" ] && [ ! -f "$envdir/target.swapped" ]; then
        touch "$envdir/target.swapped"
        python3 - "\$MOCK_TARGET_BK_TO_SWAP" <<'PY'
import hashlib, json, pathlib, sys
bk = pathlib.Path(sys.argv[1])
(bk / "dbs_backed").write_text("persona\n", encoding="utf-8")
m = json.loads((bk / "MANIFEST.json").read_text(encoding="utf-8"))
m["backed_dbs"] = ["persona"]
m["components"] = [c for c in m["components"] if not c.startswith("persona_manager.")]
(bk / "MANIFEST.json").write_text(json.dumps(m, indent=2) + "\n", encoding="utf-8")
lines = []
for name in m["components"] + ["MANIFEST.json"]:
    h = hashlib.sha256((bk / name).read_bytes()).hexdigest()
    lines.append(f"{h}  {name}")
(bk / "SHA256SUMS").write_text("\n".join(lines) + "\n", encoding="utf-8")
PY
      fi
      grep -q "MOCK_PG_DUMP_PAYLOAD"
      exit \$?
    fi
    target_db=""
    prev=""
    for a in "\$@"; do
      if [ "\$prev" = "-d" ]; then target_db="\$a"; break; fi
      prev="\$a"
    done
    echo "rollback_pg_restore:\${target_db:-unknown}" >> "$envdir/logs/pg.log"
    if [ "\${MOCK_PG_RESTORE_FAIL:-0}" = "1" ]; then
      exit 1
    fi
    if [ "\${MOCK_PG_RESTORE_FAIL_FIRST_ONLY:-0}" = "1" ]; then
      cnt=\$(grep -c '^rollback_pg_restore:' "$envdir/logs/pg.log" || true)
      if [ "\$cnt" -eq 1 ]; then exit 1; fi
    fi
    cat >/dev/null
    exit 0
    ;;
  dropdb|createdb)
    cat >/dev/null
    exit 0
    ;;
esac
EOF
  chmod 755 "$envdir/bin/pgx"

  cat > "$envdir/bin/ssh" <<EOF
#!/usr/bin/env bash
while [[ "\${1:-}" == -* ]]; do
  case "\$1" in -o) shift 2 ;; *) shift ;; esac
done
host="\${1:-}"; shift || true
cmd="\${*:-true}"
if [ "\${MOCK_SSH_FAIL_MV:-0}" = "1" ] && [[ "\$cmd" == *"mv -f"*"personad.new"* ]]; then
  if [ "\${MOCK_CORRUPT_DBS_BACKED_ON_CUTOVER:-0}" = "1" ]; then
    for f in "$envdir/ph/backup-fork/"*/dbs_backed; do
      [ -f "\$f" ] && : > "\$f"
    done
  elif [ "\${MOCK_TRUNCATE_DBS_BACKED_TO_PERSONA:-0}" = "1" ]; then
    for f in "$envdir/ph/backup-fork/"*/dbs_backed; do
      [ -f "\$f" ] && printf 'persona\n' > "\$f"
    done
  elif [ "\${MOCK_RESIGN_SNAPSHOT_SINGLE_DB:-0}" = "1" ]; then
    # 模拟磁盘快照被替换/重签为「内部自洽但仅含 persona 单库」，验证第二层独立内存基准比较（R7-01/R7-03）
    for bk in "$envdir/ph/backup-fork/"[0-9]*; do
      [ -d "\$bk" ] || continue
      python3 - "\$bk" <<'PY'
import hashlib, json, pathlib, sys
bk = pathlib.Path(sys.argv[1])
(bk / "dbs_backed").write_text("persona\n", encoding="utf-8")
for ext in ("dump", "props", "migrations"):
    p = bk / f"persona_manager.{ext}"
    if p.exists():
        p.unlink()
m = json.loads((bk / "MANIFEST.json").read_text(encoding="utf-8"))
m["backed_dbs"] = ["persona"]
m["components"] = [c for c in m["components"] if not c.startswith("persona_manager.")]
(bk / "MANIFEST.json").write_text(json.dumps(m, indent=2) + "\n", encoding="utf-8")
lines = []
for name in m["components"] + ["MANIFEST.json"]:
    h = hashlib.sha256((bk / name).read_bytes()).hexdigest()
    lines.append(f"{h}  {name}")
(bk / "SHA256SUMS").write_text("\n".join(lines) + "\n", encoding="utf-8")
PY
    done
  fi
  exit 1
fi
# 模拟手工回滚在建立 pre-rollback 恢复点拷贝 devbox2 二进制期间，目标快照意外损坏（R7-02）
if [ "\${MOCK_CORRUPT_TARGET_DURING_PRE_RB:-0}" = "1" ] && [[ "\$cmd" == *"cp -p personad personad.prev"* ]]; then
  if [ -n "\${MOCK_TARGET_BK_TO_CORRUPT:-}" ] && [ -f "\$MOCK_TARGET_BK_TO_CORRUPT/version" ]; then
    echo "corrupted-mid-flight" >> "\$MOCK_TARGET_BK_TO_CORRUPT/version"
  fi
fi
HOME="$envdir/d2" bash -c "\$cmd"
EOF
  chmod 755 "$envdir/bin/ssh"

  cat > "$envdir/bin/scp" <<EOF
#!/usr/bin/env bash
while [[ "\${1:-}" == -* ]]; do
  case "\$1" in -o) shift 2 ;; *) shift ;; esac
done
src="\$1" dst="\$2"
if [[ "\$src" == devbox2:* ]]; then
  cp -p "$envdir/d2/\${src#devbox2:}" "\$dst"
elif [[ "\$dst" == devbox2:* ]]; then
  cp -p "\$src" "$envdir/d2/\${dst#devbox2:}"
else
  cp -p "\$src" "\$dst"
fi
EOF
  chmod 755 "$envdir/bin/scp"

  echo "$envdir"
}

run_mock_deploy() {
  local envdir=$1 out_file=$2
  shift 2
  run_capture "$out_file" env \
    PERSONA_TEST_FAKE_BUILD=1 \
    PERSONA_MACHINES="${MOCK_PERSONA_MACHINES-node-primary devbox2}" \
    PERSONA_SYSTEMCTL_BIN="$envdir/bin/systemctl" \
    PERSONA_CURL_BIN="$envdir/bin/curl" \
    PERSONA_PGX_BIN="$envdir/bin/pgx" \
    PERSONA_SSH_BIN="$envdir/bin/ssh" \
    PERSONA_SCP_BIN="$envdir/bin/scp" \
    PERSONA_VERIFY_TIMEOUT="${MOCK_VERIFY_TIMEOUT:-3}" \
    PERSONA_VERIFY_INTERVAL=1 \
    PERSONA_MIN_FREE_KB=1024 \
    "$DEPLOY_SCRIPT" \
      --no-fetch --no-notify \
      --repo "$envdir/repo" \
      --persona-home "$envdir/ph" \
      --state-dir "$envdir/state" \
      "$@"
}

# 5a. --dry-run 全部预检通过 -> rc=0
e=$(setup_mock_env "dry-ok")
rc=0; run_mock_deploy "$e" "$e/out.txt" --dry-run || rc=$?
if [ "$rc" -eq 0 ] && grep -q '^DRY_RUN_VERSION=' "$e/out.txt" && grep -q '^DRY_RUN_MANIFEST=' "$e/out.txt"; then
  pass "mock --dry-run passes when all prechecks ok (rc=0)"
else
  fail "mock --dry-run ok" "rc=$rc out=$(cat "$e/out.txt")"
fi

# 5b. --dry-run DB 不可达 -> rc=1
e=$(setup_mock_env "dry-fail")
rc=0; MOCK_PG_UNREACHABLE=1 run_mock_deploy "$e" "$e/out.txt" --dry-run || rc=$?
if [ "$rc" -eq 1 ] && grep -q 'DRY_RUN_BLOCKER=.*postgres' "$e/out.txt"; then
  pass "mock --dry-run fails with rc=1 on DB unreachable"
else
  fail "mock --dry-run blocker" "rc=$rc out=$(cat "$e/out.txt")"
fi

# 5c. 停服与状态查询同时失败 -> 禁止进入快照/DB（R2-01：预检正常，在停服时刻触发 stop+show 双失败）
e=$(setup_mock_env "stop-unknown")
rc=0; MOCK_SYSTEMCTL_FAIL_AT_STOP=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
dump_cnt=$(grep -c 'pg_dump' "$e/logs/pg.log" || true)
if [ "$rc" -eq 1 ] && [ "$dump_cnt" -eq 0 ] && grep -q '无法确认停服' "$e/out.txt"; then
  pass "mock systemctl stop+show failure blocks snapshot & DB work (R2-01, pg_dump=0)"
else
  fail "mock stop+show failure" "rc=$rc dump_cnt=$dump_cnt out=$(cat "$e/out.txt")"
fi

# 5d. 正常 --deploy（含 postgres 非业务库结尾）-> rc=0 + 完整版本化快照
e=$(setup_mock_env "deploy-ok")
rc=0; run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
bk_dir=$(ls -1d "$e/ph/backup-fork/"[0-9]* 2>/dev/null | head -n 1 || true)
if [ "$rc" -eq 0 ] && [ -n "$bk_dir" ] && [ -f "$bk_dir/COMPLETE" ] && [ -f "$bk_dir/MANIFEST.json" ] && \
   [ -f "$bk_dir/SHA256SUMS" ] && [ -f "$bk_dir/web.tgz" ] && [ -f "$bk_dir/personad.devbox2" ]; then
  pass "mock --deploy succeeds with non-app db 'postgres' and self-validated snapshot"
else
  fail "mock --deploy ok" "rc=$rc bk=$bk_dir out=$(cat "$e/out.txt")"
fi

# 5e. 停服后 pg_dump 失败 -> 旧服务自动恢复、不留 COMPLETE 快照
e=$(setup_mock_env "dump-fail")
rc=0; MOCK_PG_DUMP_FAIL=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
complete_cnt=$(find "$e/ph/backup-fork" -name COMPLETE 2>/dev/null | wc -l | tr -d '[:space:]')
if [ "$rc" -ne 0 ] && [ "$(cat "$e/service.state")" = "active" ] && [ "$complete_cnt" -eq 0 ]; then
  pass "mock backup pg_dump failure restarts old service and cleans incomplete snapshot"
else
  fail "mock backup pg_dump failure" "rc=$rc svc=$(cat "$e/service.state") complete=$complete_cnt"
fi

# 5f. 切换阶段 devbox2 替换失败 -> 触发完整回滚（验证本地/远端/网页/双业务库 persona + persona_manager 全恢复，R3-01）
e=$(setup_mock_env "switch-fail")
old_v=$(cat "$e/old.ver")
rc=0; MOCK_SSH_FAIL_MV=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
cur_v=$("$e/ph/bin/personad" --version)
d2_v=$("$e/d2/.persona-hub/bin/personad" --version)
if [ "$rc" -ne 0 ] && [ "$(cat "$e/service.state")" = "active" ] && \
   [ "$cur_v" = "$old_v" ] && [ "$d2_v" = "$old_v" ] && \
   grep -q 'old-web-marker' "$e/ph/web/index.html" && \
   grep -qx 'rollback_pg_restore:persona' "$e/logs/pg.log" && \
   grep -qx 'rollback_pg_restore:persona_manager' "$e/logs/pg.log" && \
   grep -q 'rolled_back' "$e/out.txt"; then
  pass "mock cutover failure performs full rollback including BOTH persona & persona_manager under stdin-consuming pgx (R3-01)"
else
  fail "mock cutover failure" "rc=$rc cur=$cur_v d2=$d2_v pg_restores=$(grep '^rollback_pg_restore:' "$e/logs/pg.log" | tr '\n' ',') out=$(cat "$e/out.txt")"
fi

# 5g. 健康接口返回 HTTP 503 但含有效 JSON -> verify_live 必须拒绝并触发回滚（R2-12）
e=$(setup_mock_env "http-503")
old_v=$(cat "$e/old.ver")
rc=0; MOCK_HTTP_503_VALID_JSON=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
cur_v=$("$e/ph/bin/personad" --version)
if [ "$rc" -ne 0 ] && [ "$cur_v" = "$old_v" ] && grep -q 'rolled_back' "$e/out.txt"; then
  pass "mock HTTP 503 with valid JSON body rejected and rolled back (R2-12)"
else
  fail "mock HTTP 503" "rc=$rc cur=$cur_v out=$(cat "$e/out.txt")"
fi

# 5h. 严格单调截止时间复检：timeout=1s 且最后一次 machines 耗时 1.2s -> 必须判定超时回滚（R2-09）
e=$(setup_mock_env "deadline-exceeded")
old_v=$(cat "$e/old.ver")
rc=0; MOCK_VERIFY_TIMEOUT=1 MOCK_MACHINES_SLOW_SEC=1.2 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
cur_v=$("$e/ph/bin/personad" --version)
if [ "$rc" -ne 0 ] && [ "$cur_v" = "$old_v" ] && grep -q '硬上限\|超时' "$e/out.txt"; then
  pass "mock verify_live rejects completion past monotonic deadline (R2-09)"
else
  fail "mock deadline" "rc=$rc cur=$cur_v out=$(cat "$e/out.txt")"
fi

# 5i. 回滚启动成功但回滚后健康检查再失败 -> 强制再次停服，真实终态与报告一致（R2-02）
e=$(setup_mock_env "rb-verify-fail")
rc=0; MOCK_HEALTH_FAIL_NEW=1 MOCK_HEALTH_FAIL_AFTER_RB=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
if [ "$rc" -ne 0 ] && [ "$(cat "$e/service.state")" = "stopped" ] && grep -q '服务已确认停止' "$e/out.txt"; then
  pass "mock rollback post-start verify failure re-stops service accurately (R2-02)"
else
  fail "mock rb verify fail" "rc=$rc svc=$(cat "$e/service.state") out=$(cat "$e/out.txt")"
fi

# 5j. 回滚阶段 pg_restore 失败 -> 错误后不再启动服务、保持停服（C-D01 & R2-14）
e=$(setup_mock_env "restore-fail")
rc=0; MOCK_HEALTH_FAIL_NEW=1 MOCK_PG_RESTORE_FAIL=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
# 确认 pg_restore 之后最后一次 systemctl 动作是 stop 而非 start
last_svc_act=$(grep -E 'stop|start' "$e/logs/systemctl.log" | tail -n 1 || true)
if [ "$rc" -ne 0 ] && [ "$(cat "$e/service.state")" = "stopped" ] && \
   grep -q 'pg_restore 失败' "$e/out.txt" && ! grep -q 'rolled_back' "$e/out.txt" && \
   [[ "$last_svc_act" == *"stop"* ]]; then
  pass "mock pg_restore failure never restarts service and refuses false rollback success"
else
  fail "mock pg_restore failure" "rc=$rc svc=$(cat "$e/service.state") last=$last_svc_act"
fi

# 5k. 停服备份中途收到 SIGTERM -> 精确返回 143、恢复旧服并清理未完成快照（R2-14）
e=$(setup_mock_env "sigterm-backup")
rc=0; MOCK_SIGTERM_IN_DUMP=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
bk_left=$(find "$e/ph/backup-fork" -mindepth 1 -maxdepth 1 2>/dev/null | wc -l | tr -d '[:space:]')
if [ "$rc" -eq 143 ] && [ "$(cat "$e/service.state")" = "active" ] && [ "$bk_left" -eq 0 ]; then
  pass "mock SIGTERM during backup returns rc=143, restores old service, removes incomplete backup"
else
  fail "mock SIGTERM during backup" "rc=$rc svc=$(cat "$e/service.state") bk_left=$bk_left"
fi

# 5l. deploy 与 build-only 共享同一 worktree 并发互斥（R2-04）
e=$(setup_mock_env "lock-conflict")
MOCK_BUILD_SLEEP=3 run_mock_deploy "$e" "$e/bg.out" --deploy --confirm-manual &
bg_pid=$!
sleep 0.5
rc2=0; run_mock_deploy "$e" "$e/fg.out" --build-only || rc2=$?
wait "$bg_pid" || true
if [ "$rc2" -eq 1 ] && grep -q '同一编译 worktree' "$e/fg.out"; then
  pass "mock concurrent --build-only blocked by shared worktree lock during --deploy (R2-04)"
else
  fail "mock worktree lock conflict" "rc2=$rc2 fg=$(cat "$e/fg.out")"
fi

# 5m. 快照多类异常（篡改 / 缺 web.tgz / SHA256SUMS 缺条目 / dbs_backed 不一致）全部停服前拒跑（R2-03）
e="$TMP_ROOT/mock-deploy-ok"
bk_valid=$(ls -1d "$e/ph/backup-fork/"[0-9]* | head -n 1)

# 1) 缺 web.tgz
cp -a "$bk_valid" "$e/ph/backup-fork/bad-noweb"
rm -f "$e/ph/backup-fork/bad-noweb/web.tgz"
: > "$e/logs/systemctl.log"
rc=0; run_mock_deploy "$e" "$e/rb-noweb.out" --rollback "$e/ph/backup-fork/bad-noweb" --confirm-manual || rc=$?
if [ "$rc" -eq 1 ] && [ "$(grep -c 'stop' "$e/logs/systemctl.log" || true)" -eq 0 ] && grep -q 'web.tgz' "$e/rb-noweb.out"; then
  pass "mock snapshot missing web.tgz rejected pre-stop (R2-03)"
else
  fail "mock snapshot missing web.tgz" "rc=$rc out=$(cat "$e/rb-noweb.out")"
fi

# 2) SHA256SUMS 删掉一行（校验和缺条目）
cp -a "$bk_valid" "$e/ph/backup-fork/bad-sum"
grep -v 'home.tgz' "$e/ph/backup-fork/bad-sum/SHA256SUMS" > "$e/ph/backup-fork/bad-sum/SHA256SUMS.tmp"
mv "$e/ph/backup-fork/bad-sum/SHA256SUMS.tmp" "$e/ph/backup-fork/bad-sum/SHA256SUMS"
: > "$e/logs/systemctl.log"
rc=0; run_mock_deploy "$e" "$e/rb-sum.out" --rollback "$e/ph/backup-fork/bad-sum" --confirm-manual || rc=$?
if [ "$rc" -eq 1 ] && [ "$(grep -c 'stop' "$e/logs/systemctl.log" || true)" -eq 0 ]; then
  pass "mock snapshot with truncated SHA256SUMS rejected pre-stop (R2-03)"
else
  fail "mock truncated SHA256SUMS" "rc=$rc out=$(cat "$e/rb-sum.out")"
fi

# 3) dbs_backed 与 MANIFEST.json 不一致
cp -a "$bk_valid" "$e/ph/backup-fork/bad-dbs"
echo "persona" > "$e/ph/backup-fork/bad-dbs/dbs_backed"
: > "$e/logs/systemctl.log"
rc=0; run_mock_deploy "$e" "$e/rb-dbs.out" --rollback "$e/ph/backup-fork/bad-dbs" --confirm-manual || rc=$?
if [ "$rc" -eq 1 ] && [ "$(grep -c 'stop' "$e/logs/systemctl.log" || true)" -eq 0 ]; then
  pass "mock snapshot with dbs_backed vs MANIFEST mismatch rejected pre-stop (R2-03)"
else
  fail "mock dbs_backed mismatch" "rc=$rc out=$(cat "$e/rb-dbs.out")"
fi

# 5n. 手工 --rollback 目标恢复失败 -> 自动回退到 pre-rollback 恢复点并恢复上线（C-D07/R2-14）
e_rb=$(setup_mock_env "manual-rb-recover")
rc=0; run_mock_deploy "$e_rb" "$e_rb/dep.out" --deploy --confirm-manual || rc=$?
new_v=$("$e_rb/ph/bin/personad" --version)
bk_rb=$(ls -1d "$e_rb/ph/backup-fork/"[0-9]* | head -n 1)
: > "$e_rb/logs/pg.log"
rc=0; MOCK_PG_RESTORE_FAIL_FIRST_ONLY=1 run_mock_deploy "$e_rb" "$e_rb/rb-rec.out" --rollback "$bk_rb" --confirm-manual || rc=$?
after_v=$("$e_rb/ph/bin/personad" --version)
if [ "$rc" -ne 0 ] && [ "$(cat "$e_rb/service.state")" = "active" ] && [ "$after_v" = "$new_v" ] && \
   grep -q 'recovered to pre-rollback state' "$e_rb/rb-rec.out"; then
  pass "mock manual --rollback failure recovers cleanly to pre-rollback snapshot ($new_v)"
else
  fail "mock manual --rollback pre-rollback recovery" "rc=$rc svc=$(cat "$e_rb/service.state") after=$after_v want=$new_v out=$(cat "$e_rb/rb-rec.out")"
fi

# 5o. 手工 --rollback 双重失败（目标与恢复点 pg_restore 均失败）-> 确认停服（R2-02/R2-14）
rc=0; MOCK_PG_RESTORE_FAIL=1 run_mock_deploy "$e_rb" "$e_rb/rb-dbl.out" --rollback "$bk_rb" --confirm-manual || rc=$?
if [ "$rc" -ne 0 ] && [ "$(cat "$e_rb/service.state")" = "stopped" ] && grep -q '服务已确认停止' "$e_rb/rb-dbl.out"; then
  pass "mock manual --rollback double failure keeps service confirmed stopped (R2-02)"
else
  fail "mock manual --rollback double failure" "rc=$rc svc=$(cat "$e_rb/service.state") out=$(cat "$e_rb/rb-dbl.out")"
fi

# 5q. 初次停服生效瞬间收到 SIGTERM -> 阶段已登记且自动恢复旧服务、返回 143（R3-02）
e=$(setup_mock_env "sigterm-first-stop")
rc=0; MOCK_SIGTERM_ON_FIRST_STOP=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
if [ "$rc" -eq 143 ] && [ "$(cat "$e/service.state")" = "active" ]; then
  pass "mock SIGTERM right at first stop completes stage registration & restores old service (R3-02, rc=143)"
else
  fail "mock SIGTERM at first stop" "rc=$rc svc=$(cat "$e/service.state") out=$(cat "$e/out.txt")"
fi

# 5r. 恢复启动后的验活期间再次收到 SIGTERM -> 不绕过终态停服且统一以 143 退出（R3-03 & R3-05）
e=$(setup_mock_env "sigterm-rb-verify")
set +e
(
  echo "$BASHPID" > "$e/main.pid"
  MOCK_HEALTH_FAIL_NEW=1 MOCK_HEALTH_FAIL_AFTER_RB=1 MOCK_SIGTERM_IN_RB_VERIFY=1 \
    PERSONA_TEST_FAKE_BUILD=1 \
    PERSONA_MACHINES="node-primary devbox2" \
    PERSONA_SYSTEMCTL_BIN="$e/bin/systemctl" \
    PERSONA_CURL_BIN="$e/bin/curl" \
    PERSONA_PGX_BIN="$e/bin/pgx" \
    PERSONA_SSH_BIN="$e/bin/ssh" \
    PERSONA_SCP_BIN="$e/bin/scp" \
    PERSONA_VERIFY_TIMEOUT=3 \
    PERSONA_VERIFY_INTERVAL=1 \
    PERSONA_MIN_FREE_KB=1024 \
    exec "$DEPLOY_SCRIPT" --no-fetch --no-notify --repo "$e/repo" --persona-home "$e/ph" --state-dir "$e/state" --deploy --confirm-manual
) >"$e/out.txt" 2>&1 </dev/null
rc=$?
set -e
if [ "$rc" -eq 143 ] && [ -f "$e/rbverify.sig.sent" ] && [ "$(cat "$e/service.state")" = "stopped" ] && grep -q '服务已确认停止' "$e/out.txt"; then
  pass "mock SIGTERM during rollback verify executes final enforce_stopped_on_failure and exits 143 (R3-03/R3-05)"
else
  fail "mock SIGTERM in rollback verify" "rc=$rc sig_sent=$([ -f "$e/rbverify.sig.sent" ] && echo yes || echo no) svc=$(cat "$e/service.state") out=$(cat "$e/out.txt")"
fi

# 5t. --worktree 指向已有非空无关目录 -> 必须拒绝且保留原文件（R4-02）
e=$(setup_mock_env "wt-unsafe")
unsafe_wt="$e/precious-user-dir"
mkdir -p "$unsafe_wt"
echo "DO_NOT_DELETE" > "$unsafe_wt/important.txt"
rc=0; run_mock_deploy "$e" "$e/wt-unsafe.out" --build-only --worktree "$unsafe_wt" || rc=$?
if [ "$rc" -eq 1 ] && [ -f "$unsafe_wt/important.txt" ] && [ "$(cat "$unsafe_wt/important.txt")" = "DO_NOT_DELETE" ] && \
   grep -q '拒绝修改或删除非空且非本脚本受管的目录' "$e/wt-unsafe.out"; then
  pass "mock --worktree refuses non-empty unmanaged directory and preserves user files (R4-02)"
else
  fail "mock --worktree safety" "rc=$rc exists=$([ -f "$unsafe_wt/important.txt" ] && echo yes || echo no) out=$(cat "$e/wt-unsafe.out")"
fi

# 5u. dbs_backed 不可读时 rollback_from_dir 必须拒绝且不启动服务（R4-01）
e_r4="$TMP_ROOT/mock-deploy-ok"
bk_r4=$(ls -1d "$e_r4/ph/backup-fork/"[0-9]* | head -n 1)
cp -a "$bk_r4" "$e_r4/ph/backup-fork/bad-empty-dbs"
: > "$e_r4/ph/backup-fork/bad-empty-dbs/dbs_backed"
: > "$e_r4/logs/systemctl.log"
rc=0; run_mock_deploy "$e_r4" "$e_r4/rb-empty-dbs.out" --rollback "$e_r4/ph/backup-fork/bad-empty-dbs" --confirm-manual || rc=$?
if [ "$rc" -eq 1 ] && [ "$(grep -c 'stop\|start' "$e_r4/logs/systemctl.log" || true)" -eq 0 ]; then
  pass "mock empty/unreadable dbs_backed rejected before touching service or DB (R4-01)"
else
  fail "mock empty dbs_backed" "rc=$rc out=$(cat "$e_r4/rb-empty-dbs.out")"
fi

# 5s. 保留全部文件名但将一条 SHA256 摘要破坏为异常格式（63位）-> 停服前必须拒跑（R3-04）
e="$TMP_ROOT/mock-deploy-ok"
bk_valid=$(ls -1d "$e/ph/backup-fork/"[0-9]* | head -n 1)
cp -a "$bk_valid" "$e/ph/backup-fork/bad-hex"
sed -i 's/^[0-9a-f]\{64\}  version$/deadbeef  version/' "$e/ph/backup-fork/bad-hex/SHA256SUMS"
: > "$e/logs/systemctl.log"
rc=0; run_mock_deploy "$e" "$e/rb-badhex.out" --rollback "$e/ph/backup-fork/bad-hex" --confirm-manual || rc=$?
if [ "$rc" -eq 1 ] && [ "$(grep -c 'stop' "$e/logs/systemctl.log" || true)" -eq 0 ]; then
  pass "mock snapshot with malformed SHA256 digest (all filenames intact) rejected pre-stop (R3-04)"
else
  fail "mock malformed SHA256 digest" "rc=$rc out=$(cat "$e/rb-badhex.out")"
fi

# 5v. 快照目录重名碰撞（无 COMPLETE 标记但含保留文件）：部署与手工回滚双路径均拒覆盖且绝不误删既有目录（R5-01）
e_col=$(setup_mock_env "bk-collision-deploy")
mkdir -p "$e_col/ph/backup-fork/20261216-999999"
echo "PRESERVE_ME" > "$e_col/ph/backup-fork/20261216-999999/keep.txt"
rc=0; PERSONA_TEST_BACKUP_TS="20261216-999999" run_mock_deploy "$e_col" "$e_col/out.txt" --deploy --confirm-manual || rc=$?
if [ "$rc" -ne 0 ] && [ "$(cat "$e_col/service.state")" = "active" ] && \
   [ -f "$e_col/ph/backup-fork/20261216-999999/keep.txt" ] && \
   [ "$(cat "$e_col/ph/backup-fork/20261216-999999/keep.txt")" = "PRESERVE_ME" ]; then
  pass "mock deploy snapshot collision refuses overwrite AND preserves existing unmanaged directory (R5-01)"
else
  fail "mock deploy snapshot collision" "rc=$rc svc=$(cat "$e_col/service.state") keep_exists=$([ -f "$e_col/ph/backup-fork/20261216-999999/keep.txt" ] && echo yes || echo no)"
fi

e_col_rb="$TMP_ROOT/mock-deploy-ok"
bk_col_valid=$(ls -1d "$e_col_rb/ph/backup-fork/"[0-9]* | head -n 1)
mkdir -p "$e_col_rb/ph/backup-fork/pre-rollback-fixed-collide"
echo "PRESERVE_RB" > "$e_col_rb/ph/backup-fork/pre-rollback-fixed-collide/keep.txt"
rc=0; PERSONA_TEST_PRE_RB_SUFFIX="fixed-collide" run_mock_deploy "$e_col_rb" "$e_col_rb/rb-collide.out" --rollback "$bk_col_valid" --confirm-manual || rc=$?
if [ "$rc" -ne 0 ] && [ "$(cat "$e_col_rb/service.state")" = "active" ] && \
   [ -f "$e_col_rb/ph/backup-fork/pre-rollback-fixed-collide/keep.txt" ] && \
   [ "$(cat "$e_col_rb/ph/backup-fork/pre-rollback-fixed-collide/keep.txt")" = "PRESERVE_RB" ]; then
  pass "mock manual rollback pre-rollback collision refuses overwrite AND preserves existing directory (R5-01)"
else
  fail "mock rollback snapshot collision" "rc=$rc svc=$(cat "$e_col_rb/service.state") keep_exists=$([ -f "$e_col_rb/ph/backup-fork/pre-rollback-fixed-collide/keep.txt" ] && echo yes || echo no)"
fi

# 5w. 预检通过后、进入 rollback_from_dir 恢复阶段 dbs_backed 不可读/被清空 -> 恢复引擎拒跑且零 pg_restore（R5-02）
e_rb_dbs=$(setup_mock_env "rb-engine-empty-dbs")
rc=0; MOCK_SSH_FAIL_MV=1 MOCK_CORRUPT_DBS_BACKED_ON_CUTOVER=1 run_mock_deploy "$e_rb_dbs" "$e_rb_dbs/out.txt" --deploy --confirm-manual || rc=$?
restore_exec_cnt=$(grep -c '^rollback_pg_restore:' "$e_rb_dbs/logs/pg.log" || true)
if [ "$rc" -ne 0 ] && [ "$restore_exec_cnt" -eq 0 ] && [ "$(cat "$e_rb_dbs/service.state")" = "stopped" ] && \
   grep -q '恢复前快照完整性复检失败\|无法读取有效恢复清单' "$e_rb_dbs/out.txt"; then
  pass "mock rollback_from_dir directly rejects unreadable/empty dbs_backed with 0 pg_restore and stops service (R5-02)"
else
  fail "mock rollback_from_dir empty dbs_backed" "rc=$rc restores=$restore_exec_cnt svc=$(cat "$e_rb_dbs/service.state") out=$(cat "$e_rb_dbs/out.txt")"
fi

# 5x. 预检通过后、进入 rollback_from_dir 时 dbs_backed 部分截断为仅剩 persona -> 拒跑、零 pg_restore、终态停服（R6-01）
e_rb_trunc=$(setup_mock_env "rb-engine-partial-trunc")
rc=0; MOCK_SSH_FAIL_MV=1 MOCK_TRUNCATE_DBS_BACKED_TO_PERSONA=1 run_mock_deploy "$e_rb_trunc" "$e_rb_trunc/out.txt" --deploy --confirm-manual || rc=$?
trunc_restore_cnt=$(grep -c '^rollback_pg_restore:' "$e_rb_trunc/logs/pg.log" || true)
trunc_drop_cnt=$(grep -c '^dropdb ' "$e_rb_trunc/logs/pg.log" || true)
if [ "$rc" -ne 0 ] && [ "$trunc_restore_cnt" -eq 0 ] && [ "$trunc_drop_cnt" -eq 0 ] && \
   [ "$(cat "$e_rb_trunc/service.state")" = "stopped" ] && \
   grep -q '恢复前快照完整性复检失败\|独立可信基准' "$e_rb_trunc/out.txt"; then
  pass "mock rollback_from_dir rejects partially truncated dbs_backed (only persona) with 0 DB changes and stops service (R6-01)"
else
  fail "mock rollback_from_dir partial trunc" "rc=$rc restores=$trunc_restore_cnt drops=$trunc_drop_cnt svc=$(cat "$e_rb_trunc/service.state") out=$(cat "$e_rb_trunc/out.txt")"
fi

# 5y. 磁盘快照内部完全自洽（重签 SHA256SUMS + MANIFEST 仅单库 persona），但独立内存基准为双库 -> 第二层比较精准拦截（R7-01 & R7-03）
e_r7_base=$(setup_mock_env "rb-engine-resigned-single-db")
rc=0; MOCK_SSH_FAIL_MV=1 MOCK_RESIGN_SNAPSHOT_SINGLE_DB=1 run_mock_deploy "$e_r7_base" "$e_r7_base/out.txt" --deploy --confirm-manual || rc=$?
r7_restores=$(grep -c '^rollback_pg_restore:' "$e_r7_base/logs/pg.log" || true)
r7_drops=$(grep -c '^dropdb ' "$e_r7_base/logs/pg.log" || true)
if [ "$rc" -ne 0 ] && [ "$r7_restores" -eq 0 ] && [ "$r7_drops" -eq 0 ] && \
   [ "$(cat "$e_r7_base/service.state")" = "stopped" ] && \
   grep -q '独立可信基准' "$e_r7_base/out.txt"; then
  pass "mock rollback_from_dir rejects internally-valid single-DB snapshot against 2-DB memory baseline (R7-01/R7-03)"
else
  fail "mock resigned single-DB baseline mismatch" "rc=$rc restores=$r7_restores drops=$r7_drops svc=$(cat "$e_r7_base/service.state") out=$(cat "$e_r7_base/out.txt")"
fi

# 5z. 手工 --rollback 目标快照在建立恢复点期间损坏 -> RB_MUTATED=0 无破坏直接重启原服务，0 dropdb / 0 pg_restore（R7-02 & R7-03）
e_r7_nomut=$(setup_mock_env "manual-rb-pre-mutation-reject")
rc=0; run_mock_deploy "$e_r7_nomut" "$e_r7_nomut/dep.out" --deploy --confirm-manual || rc=$?
cur_before_rb=$("$e_r7_nomut/ph/bin/personad" --version)
bk_target_r7=$(ls -1d "$e_r7_nomut/ph/backup-fork/"[0-9]* | head -n 1)
: > "$e_r7_nomut/logs/pg.log"
rc=0; MOCK_CORRUPT_TARGET_DURING_PRE_RB=1 MOCK_TARGET_BK_TO_CORRUPT="$bk_target_r7" \
  run_mock_deploy "$e_r7_nomut" "$e_r7_nomut/rb-nomut.out" --rollback "$bk_target_r7" --confirm-manual || rc=$?
cur_after_rb=$("$e_r7_nomut/ph/bin/personad" --version)
r7_nomut_drops=$(grep -c '^dropdb ' "$e_r7_nomut/logs/pg.log" || true)
r7_nomut_restores=$(grep -c '^rollback_pg_restore:' "$e_r7_nomut/logs/pg.log" || true)
if [ "$rc" -ne 0 ] && [ "$r7_nomut_drops" -eq 0 ] && [ "$r7_nomut_restores" -eq 0 ] && \
   [ "$(cat "$e_r7_nomut/service.state")" = "active" ] && [ "$cur_after_rb" = "$cur_before_rb" ] && \
   grep -q '0 DB rebuild' "$e_r7_nomut/rb-nomut.out"; then
  pass "mock manual --rollback target corruption before mutation restarts original service with 0 DB rebuild (R7-02/R7-03)"
else
  fail "mock manual rollback pre-mutation reject" "rc=$rc drops=$r7_nomut_drops restores=$r7_nomut_restores svc=$(cat "$e_r7_nomut/service.state") cur=$cur_after_rb want=$cur_before_rb out=$(cat "$e_r7_nomut/rb-nomut.out")"
fi

# 5za. 手工 --rollback 首次校验中途磁盘快照被替换为内部自洽单库快照 -> TARGET_BACKED 保持原始双库内存基准，复检拦截且 0 DB 重建（R8-01）
e_r8=$(setup_mock_env "manual-rb-mid-validate-swap")
rc=0; run_mock_deploy "$e_r8" "$e_r8/dep.out" --deploy --confirm-manual || rc=$?
cur_r8_before=$("$e_r8/ph/bin/personad" --version)
bk_r8_target=$(ls -1d "$e_r8/ph/backup-fork/"[0-9]* | head -n 1)
: > "$e_r8/logs/pg.log"
rc=0; MOCK_SWAP_TARGET_TO_SINGLE_DB_IN_VALIDATE=1 MOCK_TARGET_BK_TO_SWAP="$bk_r8_target" \
  run_mock_deploy "$e_r8" "$e_r8/rb-swap.out" --rollback "$bk_r8_target" --confirm-manual || rc=$?
cur_r8_after=$("$e_r8/ph/bin/personad" --version)
r8_drops=$(grep -c '^dropdb ' "$e_r8/logs/pg.log" || true)
r8_restores=$(grep -c '^rollback_pg_restore:' "$e_r8/logs/pg.log" || true)
if [ "$rc" -ne 0 ] && [ "$r8_drops" -eq 0 ] && [ "$r8_restores" -eq 0 ] && \
   [ "$(cat "$e_r8/service.state")" = "active" ] && [ "$cur_r8_after" = "$cur_r8_before" ] && \
   grep -q '独立可信基准' "$e_r8/rb-swap.out"; then
  pass "mock manual --rollback catches mid-validate swap to single-DB snapshot via Python-exported baseline with 0 DB rebuild (R8-01)"
else
  fail "mock mid-validate swap" "rc=$rc drops=$r8_drops restores=$r8_restores svc=$(cat "$e_r8/service.state") cur=$cur_r8_after want=$cur_r8_before out=$(cat "$e_r8/rb-swap.out")"
fi

# 5p. 完整快照手工 --rollback 成功 -> 断言新增带 COMPLETE 的 pre-rollback 恢复点、保留未知库、成功恢复旧版本（R6-02）
e="$TMP_ROOT/mock-deploy-ok"
old_v=$(cat "$e/old.ver")
pre_rb_before=$(find "$e/ph/backup-fork" -maxdepth 2 -path "$e/ph/backup-fork/pre-rollback-*/COMPLETE" 2>/dev/null | wc -l | tr -d '[:space:]')
rc=0; MOCK_EXTRA_DB=1 run_mock_deploy "$e" "$e/rb-ok.out" --rollback "$bk_valid" --confirm-manual || rc=$?
cur_v=$("$e/ph/bin/personad" --version)
pre_rb_after=$(find "$e/ph/backup-fork" -maxdepth 2 -path "$e/ph/backup-fork/pre-rollback-*/COMPLETE" 2>/dev/null | wc -l | tr -d '[:space:]')
if [ "$rc" -eq 0 ] && [ "$cur_v" = "$old_v" ] && [ "$pre_rb_after" -eq "$((pre_rb_before + 1))" ] && [ ! -f "$e/logs/pg_rename.log" ]; then
  pass "mock manual --rollback creates new COMPLETE pre-rollback snapshot (+1), preserves unknown DBs, restores $old_v (R6-02)"
else
  fail "mock manual --rollback ok" "rc=$rc cur=$cur_v want=$old_v pre_rb_before=$pre_rb_before pre_rb_after=$pre_rb_after"
fi

# 5q. 未设置或多行 --machines/PERSONA_MACHINES 时，--dry-run 与 --rollback 均在参数校验期即刻拒绝（rc=2，0 停服、0 数据库操作）
e_nom=$(setup_mock_env "no-machines")
: > "$e_nom/logs/pg.log"
: > "$e_nom/logs/systemctl.log"
rc_d=0; MOCK_PERSONA_MACHINES="" run_mock_deploy "$e_nom" "$e_nom/dry-nom.out" --dry-run || rc_d=$?
rc_r=0; MOCK_PERSONA_MACHINES="" run_mock_deploy "$e_nom" "$e_nom/rb-nom.out" --rollback "$bk_valid" --confirm-manual || rc_r=$?
rc_ml_env_lf=0; MOCK_PERSONA_MACHINES=$'node-primary\ndevbox2' run_mock_deploy "$e_nom" "$e_nom/dry-ml-lf.out" --dry-run || rc_ml_env_lf=$?
rc_ml_env_cr=0; MOCK_PERSONA_MACHINES=$'node-primary\rdevbox2' run_mock_deploy "$e_nom" "$e_nom/dry-ml-cr.out" --dry-run || rc_ml_env_cr=$?
rc_ml_cli_rb=0; MOCK_PERSONA_MACHINES="" run_mock_deploy "$e_nom" "$e_nom/rb-ml-cli.out" --rollback "$bk_valid" --machines $'node-primary\ndevbox2' --confirm-manual || rc_ml_cli_rb=$?
if [ "$rc_d" -eq 2 ] && [ "$rc_r" -eq 2 ] && [ "$rc_ml_env_lf" -eq 2 ] && [ "$rc_ml_env_cr" -eq 2 ] && [ "$rc_ml_cli_rb" -eq 2 ] && [ ! -s "$e_nom/logs/pg.log" ] && [ ! -s "$e_nom/logs/systemctl.log" ]; then
  pass "mock --dry-run and --rollback reject missing/multiline(LF/CR env & CLI) PERSONA_MACHINES/--machines immediately (rc=2, 0 DB, 0 stop)"
else
  fail "mock missing/multiline machines guard" "rc_d=$rc_d rc_r=$rc_r lf=$rc_ml_env_lf cr=$rc_ml_env_cr cli_rb=$rc_ml_cli_rb pg=$(wc -l < "$e_nom/logs/pg.log") sc=$(wc -l < "$e_nom/logs/systemctl.log")"
fi

# 5r. 运行态或 socket 仍在监听时 --rollback 遇 /api/v1/machines 500 或未注册节点，均停服前 Fail-Closed（0 stop、0 DB）；双单元均 STOPPED 时允许显式 --machines 应急回滚
: > "$e/logs/systemctl.log"
: > "$e/logs/pg.log"
rc=0; MOCK_MACHINES_HTTP_500=1 \
  run_mock_deploy "$e" "$e/rb-500.out" --rollback "$bk_valid" --confirm-manual || rc=$?
stops_500=$(grep -c 'stop' "$e/logs/systemctl.log" || true)
pg_500=$(wc -l < "$e/logs/pg.log" | tr -d '[:space:]')
: > "$e/logs/systemctl.log"
: > "$e/logs/pg.log"
rc2=0; MOCK_PERSONA_MACHINES="" \
  run_mock_deploy "$e" "$e/rb-badmachine.out" --rollback "$bk_valid" --machines "unknown-node-xyz" --confirm-manual || rc2=$?
stops_bm=$(grep -c 'stop' "$e/logs/systemctl.log" || true)
pg_bm=$(wc -l < "$e/logs/pg.log" | tr -d '[:space:]')
# 模拟 service=inactive 但 socket=active 时不得走应急旁路
e_emerg=$(setup_mock_env "rb-emergency")
rc_dep_em=0; run_mock_deploy "$e_emerg" "$e_emerg/dep.out" --deploy --confirm-manual || rc_dep_em=$?
bk_emerg=$(ls -1d "$e_emerg/ph/backup-fork/"[0-9]* | head -n 1)
old_emerg=$(cat "$e_emerg/old.ver")
echo "inactive" > "$e_emerg/service.state"
echo "active" > "$e_emerg/socket.state"
: > "$e_emerg/logs/systemctl.log"
: > "$e_emerg/logs/pg.log"
rc_sock=0; MOCK_MACHINES_HTTP_500=1 MOCK_PERSONA_MACHINES="" \
  run_mock_deploy "$e_emerg" "$e_emerg/rb-sock.out" --rollback "$bk_emerg" --machines "node-primary devbox2" --confirm-manual || rc_sock=$?
stops_sock=$(grep -c 'stop' "$e_emerg/logs/systemctl.log" || true)
pg_sock=$(wc -l < "$e_emerg/logs/pg.log" | tr -d '[:space:]')
# 模拟双单元均已停服应急回滚：即使 /api/v1/machines 停服前不可达，只要显式提供 --machines，仍可执行完整回滚并拉起验活
echo "inactive" > "$e_emerg/socket.state"
rc3=0; MOCK_PERSONA_MACHINES="" \
  run_mock_deploy "$e_emerg" "$e_emerg/rb-emerg.out" --rollback "$bk_emerg" --machines "node-primary devbox2" --confirm-manual || rc3=$?
cur_emerg=$("$e_emerg/ph/bin/personad" --version)
if [ "$rc" -eq 1 ] && [ "$stops_500" -eq 0 ] && [ "$pg_500" -eq 0 ] && \
   [ "$rc2" -eq 1 ] && [ "$stops_bm" -eq 0 ] && [ "$pg_bm" -eq 0 ] && [ "$(cat "$e/service.state")" = "active" ] && \
   [ "$rc_dep_em" -eq 0 ] && [ "$rc_sock" -eq 1 ] && [ "$stops_sock" -eq 0 ] && [ "$pg_sock" -eq 0 ] && \
   [ "$rc3" -eq 0 ] && [ "$cur_emerg" = "$old_emerg" ] && [ "$(cat "$e_emerg/service.state")" = "active" ]; then
  pass "mock manual --rollback blocks active/socket-listening HTTP-500 & unregistered IDs pre-stop (0 stop, 0 DB) and allows dual-STOPPED emergency rollback with explicit --machines"
else
  fail "mock rollback machines pre-stop guard" "rc=$rc stops=$stops_500 pg=$pg_500 rc2=$rc2 stops2=$stops_bm pg2=$pg_bm rc_sock=$rc_sock stops_sock=$stops_sock pg_sock=$pg_sock rc3=$rc3 cur=$cur_emerg want=$old_emerg"
fi

echo "=== 6. E2E 脱敏、身份强校验、隔离 Go 环境、Docker 清理失败与多级进程清理测试 ==="
cat > "$TMP_ROOT/fake-prod-manager.json" <<'JSON'
{
  "database_name": "persona_manager",
  "database_url": "postgres://persona:SUPER_SECRET_PASS@127.0.0.1:18661/persona",
  "token": "LEAKED_TOKEN_12345",
  "webhook_url": "https://open.feishu.cn/open-apis/bot/v2/hook/secret",
  "machines": [
    {"id": "devbox2", "ssh_host": "devbox2", "remote_bin": "/home/x/personad"}
  ],
  "inbox": {
    "agent": {"enabled": true},
    "hard_filter": {"lark": true}
  },
  "connector_gate": [
    {"connector": "lark", "action": "POST /conversations/*/read-position", "decision": "allow"}
  ],
  "assistant": {
    "command_gate": {
      "relax_non_gated_bypass_scripts": true,
      "rules": [
        {"name": "confirm-ol-send-messages", "executables": ["ol"], "action": "confirm"}
      ]
    },
    "api_secret": "TOP_SECRET_KEY"
  }
}
JSON

"$E2E_SCRIPT" --sanitize-only "$TMP_ROOT/fake-prod-manager.json" "$TMP_ROOT/sanitized-manager.json"
if python3 - "$TMP_ROOT/sanitized-manager.json" <<'PY'
import json, stat, os, sys
p = sys.argv[1]
mode = stat.S_IMODE(os.stat(p).st_mode)
assert mode == 0o600, f"expected 0600, got {oct(mode)}"
text = open(p, "r", encoding="utf-8").read()
d = json.loads(text)
for forbidden in ("SUPER_SECRET_PASS", "LEAKED_TOKEN_12345", "TOP_SECRET_KEY", "devbox2", "feishu.cn", "database_name", "database_url"):
    assert forbidden not in text, f"sensitive string survived sanitization: {forbidden}"
assert d["machines"] == [], "machines must be empty"
assert d["inbox"]["agent"]["enabled"] is False, "inbox.agent.enabled must be False"
assert len(d["connector_gate"]) == 1, "connector_gate rule lost"
assert d["assistant"]["command_gate"]["rules"][0]["name"] == "confirm-ol-send-messages", "command_gate rule lost"
PY
then
  pass "sanitize_manager_config strips secrets/machines and preserves rules (0600)"
else
  fail "sanitize_manager_config" "脱敏校验失败"
fi

# 6a. 外部二进制缺少 BUILD_MANIFEST.json -> 即使短 SHA 匹配也必须 FAIL（R2-06）
mkdir -p "$TMP_ROOT/no-manifest-bin"
head_short=$(git -C "$REPO_ROOT" rev-parse --short=10 HEAD)
cat > "$TMP_ROOT/no-manifest-bin/personad" <<EOF
#!/usr/bin/env bash
echo "${head_short}-fork-202612160000"
EOF
chmod 755 "$TMP_ROOT/no-manifest-bin/personad"
rc=0
run_capture "$TMP_ROOT/nomanifest.out" "$E2E_SCRIPT" --binary "$TMP_ROOT/no-manifest-bin/personad" --skip-go-contracts --no-prod-config || rc=$?
if [ "$rc" -ne 0 ] && grep -q '缺少必需的 BUILD_MANIFEST.json' "$TMP_ROOT/nomanifest.out"; then
  pass "e2e rejects external --binary without BUILD_MANIFEST.json even with --skip-go-contracts (R2-06)"
else
  fail "e2e missing manifest rejection" "rc=$rc out=$(cat "$TMP_ROOT/nomanifest.out")"
fi

# 6b. 隔离 Go 环境变量校验（R2-08：确保 env -i 隔离 HOME/PERSONA_HOME/TMPDIR/DSN 且不泄露外层变量）
rc=0
run_capture "$TMP_ROOT/goenv.out" env HOST_SECRET_LEAK=SHOULD_NOT_APPEAR "$E2E_SCRIPT" --self-test-go-env || rc=$?
if [ "$rc" -eq 0 ] && \
   grep -q '^HOME=/tmp/persona-fork-e2e-' "$TMP_ROOT/goenv.out" && \
   grep -q '^PERSONA_HOME=/tmp/persona-fork-e2e-' "$TMP_ROOT/goenv.out" && \
   grep -q '^TMPDIR=/tmp/persona-fork-e2e-' "$TMP_ROOT/goenv.out" && \
   grep -q '^PERSONA_TEST_DATABASE_URL=postgres://isolated:' "$TMP_ROOT/goenv.out" && \
   ! grep -q 'HOST_SECRET_LEAK' "$TMP_ROOT/goenv.out"; then
  pass "e2e run_isolated_go enforces clean isolated env for both list and test (R2-08)"
else
  fail "e2e isolated go env" "rc=$rc out=$(cat "$TMP_ROOT/goenv.out")"
fi

# 6c. Docker 清理与查询同时失败必须报错（R2-10）
rc=0
run_capture "$TMP_ROOT/dockerfail.out" "$E2E_SCRIPT" --self-test-docker-fail || rc=$?
if [ "$rc" -eq 0 ] && grep -q 'SELF_TEST_DOCKER_ERRORS=.*无法核验临时容器' "$TMP_ROOT/dockerfail.out"; then
  pass "e2e detects unverified Docker cleanup failure (R2-10)"
else
  fail "e2e docker cleanup failure detection" "rc=$rc out=$(cat "$TMP_ROOT/dockerfail.out")"
fi

# 6d. 正常 EXIT 多级子进程清理
rc=0
run_capture "$TMP_ROOT/cleanup.out" "$E2E_SCRIPT" --self-test-cleanup || rc=$?
assert_rc "e2e --self-test-cleanup (multi-level process tree)" 0 "$rc" "$(cat "$TMP_ROOT/cleanup.out")"
st_work=$(awk -F= '$1=="SELF_TEST_WORK"{print $2}' "$TMP_ROOT/cleanup.out")
st_gc=$(awk -F= '$1=="SELF_TEST_GRANDCHILD_PID"{print $2}' "$TMP_ROOT/cleanup.out")
if [ -n "$st_work" ] && [ ! -d "$st_work" ] && [ -n "$st_gc" ] && ! kill -0 "$st_gc" 2>/dev/null; then
  pass "e2e normal EXIT cleaned temp dir and grandchild pid=$st_gc"
else
  fail "e2e normal EXIT cleanup" "work=$st_work gc=$st_gc"
fi

# 6e. SIGTERM 中断多级子进程清理与退出码 143
"$E2E_SCRIPT" --self-test-cleanup-wait >"$TMP_ROOT/cleanup-sig.out" 2>&1 &
sig_runner=$!
for _ in $(seq 1 50); do
  grep -q '^SELF_TEST_READY=1$' "$TMP_ROOT/cleanup-sig.out" 2>/dev/null && break
  sleep 0.1
done
kill -TERM "$sig_runner" 2>/dev/null || true
sig_rc=0
set +e
wait "$sig_runner"
sig_rc=$?
set -e
sig_work=$(awk -F= '$1=="SELF_TEST_WORK"{print $2}' "$TMP_ROOT/cleanup-sig.out")
sig_gc=$(awk -F= '$1=="SELF_TEST_GRANDCHILD_PID"{print $2}' "$TMP_ROOT/cleanup-sig.out")
if [ "$sig_rc" -eq 143 ] && [ -n "$sig_work" ] && [ ! -d "$sig_work" ] && [ -n "$sig_gc" ] && ! kill -0 "$sig_gc" 2>/dev/null; then
  pass "e2e SIGTERM returned rc=143 and cleaned temp dir + grandchild pid=$sig_gc"
else
  fail "e2e SIGTERM cleanup" "rc=$sig_rc work=$sig_work gc=$sig_gc"
fi

echo "=== 7. 生产 personad.service 有效状态零变化校验 ==="
POST_PROD=$(read_prod_state)
if [[ "$PRE_PROD" == OK\ * ]] && [ "$PRE_PROD" = "$POST_PROD" ]; then
  pass "production personad.service untouched ($POST_PROD)"
else
  fail "production personad.service untouched" "有效状态核验失败：pre=($PRE_PROD) post=($POST_PROD)"
fi

echo ""
echo "========================================"
echo "test_fork_scripts summary: PASS=$PASS FAIL=$FAIL SKIP=$SKIP"
echo "========================================"
[ "$FAIL" -eq 0 ]
