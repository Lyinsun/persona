#!/usr/bin/env bash
# ==============================================================================
# scripts/test_fork_scripts.sh
# 针对 deploy/persona-fork-deploy.sh 与 scripts/fork-isolated-e2e.sh 的全隔离自动化测试
#
# 覆盖范围：
#   1. bash -n 语法检查 + shellcheck（如本机已安装）+ umask 077 基线
#   2. Fork 远端 URL 白名单 Fail-Closed（含精确阶段断言，杜绝假通过）
#   3. 严格手动触发闸门（无 --confirm-manual / BOTMUX_AUTO / CRON_RUNNING 必拒）
#   4. 全隔离替身状态机测试（绝不触碰现网）：
#      - --dry-run 正常通过 (rc=0) 与预检阻断失败 (rc=1)
#      - --deploy 正常成功（含非业务库 postgres 结尾，回归 C-D03）与 MANIFEST.json 生成
#      - 停服后 pg_dump 失败 -> 旧服务恢复、不留 COMPLETE 快照
#      - 切换阶段远端替换失败 -> 触发完整回滚恢复旧版本
#      - 健康检查超时失败 -> 自动回滚并恢复旧版本
#      - 回滚阶段 pg_restore 失败 -> 服务保持停止，绝不报回滚成功
#      - 停服备份阶段收到 SIGTERM -> 触发旧服务恢复
#      - 缺失组件/篡改 SHA256SUMS 历史快照 -> 停服前拒绝（systemctl stop=0）
#      - 手动 --rollback 完整快照 -> 先建 pre-rollback 恢复点、不擅改未知库、回滚成功
#   5. 脱敏函数与多级子进程树正常退出 / SIGTERM 清理测试
#   6. 有效生产 personad.service MainPID/NRestarts 全程未变核验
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

echo "=== 3. Fork 远端 URL 白名单 Fail-Closed 测试 ==="
BAD_URLS=(
  "https://github.com/nwverse/persona.git"
  "git@github.com:nwverse/persona.git"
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
  "git@github.com:Lyinsun/persona.git"
  "ssh://git@github.com/Lyinsun/persona.git"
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

echo "=== 5. 全隔离替身状态机测试（dry-run / deploy / 故障回滚 / SIGTERM / manual rollback） ==="
setup_mock_env() {
  local name=$1
  local envdir="$TMP_ROOT/mock-$name"
  mkdir -p "$envdir/bin" "$envdir/ph/bin" "$envdir/ph/web" "$envdir/ph/managers/assistant" \
    "$envdir/d2/.persona-hub/bin" "$envdir/state" "$envdir/repo" "$envdir/logs"

  make_dummy_repo "$envdir/repo" "https://github.com/Lyinsun/persona.git"
  local base_sha
  base_sha=$(git -C "$envdir/repo" rev-parse --short=10 HEAD)
  local old_ver="${base_sha}-fork-202612150000"
  # 再提交一个新 commit 作为待部署目标
  echo "v2" > "$envdir/repo/README.md"
  git -C "$envdir/repo" add README.md
  git -C "$envdir/repo" commit -q -m "feature commit"

  # 初始本地与远端旧二进制、旧网页、hub.json
  cat > "$envdir/ph/bin/personad" <<EOF
#!/usr/bin/env bash
if [ "\${1:-}" = "--version" ]; then echo "$old_ver"; exit 0; fi
exit 0
EOF
  chmod 755 "$envdir/ph/bin/personad"
  cp -p "$envdir/ph/bin/personad" "$envdir/d2/.persona-hub/bin/personad"
  echo "old-web" > "$envdir/ph/web/index.html"
  echo '{"token":"mock-token-only"}' > "$envdir/ph/hub.json"
  chmod 600 "$envdir/ph/hub.json"
  echo '{"ok":true}' > "$envdir/ph/managers/assistant/manager.json"
  echo "active" > "$envdir/service.state"
  echo "$old_ver" > "$envdir/old.ver"
  : > "$envdir/logs/systemctl.log"
  : > "$envdir/logs/pg.log"

  # mock systemctl
  cat > "$envdir/bin/systemctl" <<EOF
#!/usr/bin/env bash
echo "\$*" >> "$envdir/logs/systemctl.log"
case "\$*" in
  *"is-active"*)
    [ "\$(cat "$envdir/service.state")" = "active" ]
    ;;
  *"stop"*)
    echo "stopped" > "$envdir/service.state"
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

  # mock curl（根据当前 service.state 和本地/远端二进制版本实时返回 health / machines）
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
  [ -n "\$write_fmt" ] && printf '000'
  exit 7
fi
local_v=\$("$envdir/ph/bin/personad" --version 2>/dev/null || echo "")
d2_v=\$("$envdir/d2/.persona-hub/bin/personad" --version 2>/dev/null || echo "")
if [ "\${MOCK_HEALTH_FAIL_NEW:-0}" = "1" ] && [ "\$local_v" != "$old_ver" ]; then
  if [ -n "\$write_fmt" ]; then printf '503'; exit 0; fi
  echo '{"version":"broken"}'
  exit 0
fi
if [ -n "\$write_fmt" ]; then
  printf '200'
  exit 0
fi
case "\$url" in
  */api/v1/health)
    echo "{\"version\":\"\$local_v\"}"
    ;;
  */api/v1/machines)
    echo "{\"machines\":[{\"id\":\"n36-003-181\",\"online\":true,\"node_version\":\"\$local_v\"},{\"id\":\"devbox2\",\"online\":true,\"node_version\":\"\$d2_v\"}]}"
    ;;
  */api/v1/hub/update)
    echo '{"auto":false}'
    ;;
  */api/v1/extensions/-/upgrades)
    echo '{"auto":false}'
    ;;
  *)
    echo '{}'
    ;;
esac
EOF
  chmod 755 "$envdir/bin/curl"

  # mock pgx（注意 db_list 最后一个库固定为非业务库 postgres，精准回归 C-D03）
  cat > "$envdir/bin/pgx" <<EOF
#!/usr/bin/env bash
echo "\$*" >> "$envdir/logs/pg.log"
cmd="\${1:-}"; shift || true
if [ "\${MOCK_PG_UNREACHABLE:-0}" = "1" ]; then
  exit 1
fi
case "\$cmd" in
  psql)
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
      grep -q "MOCK_PG_DUMP_PAYLOAD"
      exit \$?
    fi
    if [ "\${MOCK_PG_RESTORE_FAIL:-0}" = "1" ]; then
      exit 1
    fi
    cat >/dev/null
    exit 0
    ;;
  dropdb|createdb)
    exit 0
    ;;
esac
EOF
  chmod 755 "$envdir/bin/pgx"

  # mock ssh / scp（映射 devbox2 到 $envdir/d2）
  cat > "$envdir/bin/ssh" <<EOF
#!/usr/bin/env bash
while [[ "\${1:-}" == -* ]]; do
  case "\$1" in -o) shift 2 ;; *) shift ;; esac
done
host="\${1:-}"; shift || true
cmd="\${*:-true}"
if [ "\${MOCK_SSH_FAIL_MV:-0}" = "1" ] && [[ "\$cmd" == *"mv -f"*"personad.new"* ]]; then
  exit 1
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
    PERSONA_SYSTEMCTL_BIN="$envdir/bin/systemctl" \
    PERSONA_CURL_BIN="$envdir/bin/curl" \
    PERSONA_PGX_BIN="$envdir/bin/pgx" \
    PERSONA_SSH_BIN="$envdir/bin/ssh" \
    PERSONA_SCP_BIN="$envdir/bin/scp" \
    PERSONA_VERIFY_TIMEOUT=3 \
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

# 5b. --dry-run 遇到 DB 不可达 -> rc=1 且输出 DRY_RUN_BLOCKER（修复 C-D09）
e=$(setup_mock_env "dry-fail")
rc=0; MOCK_PG_UNREACHABLE=1 run_mock_deploy "$e" "$e/out.txt" --dry-run || rc=$?
if [ "$rc" -eq 1 ] && grep -q 'DRY_RUN_BLOCKER=.*postgres' "$e/out.txt"; then
  pass "mock --dry-run fails with rc=1 on DB unreachable (C-D09)"
else
  fail "mock --dry-run blocker" "rc=$rc out=$(cat "$e/out.txt")"
fi

# 5c. 正常 --deploy（含 postgres 非业务库结尾，回归 C-D03）-> rc=0 + 完整 MANIFEST.json 快照
e=$(setup_mock_env "deploy-ok")
rc=0; run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
bk_dir=$(ls -1d "$e/ph/backup-fork/"* 2>/dev/null | head -n 1 || true)
if [ "$rc" -eq 0 ] && [ -n "$bk_dir" ] && [ -f "$bk_dir/COMPLETE" ] && [ -f "$bk_dir/MANIFEST.json" ] && \
   [ -f "$bk_dir/SHA256SUMS" ] && [ -f "$bk_dir/web.tgz" ] && [ -f "$bk_dir/personad.devbox2" ]; then
  pass "mock --deploy succeeds with non-app db 'postgres' and full versioned snapshot (C-D03/C-D05)"
else
  fail "mock --deploy ok" "rc=$rc bk=$bk_dir out=$(cat "$e/out.txt")"
fi

# 5d. 停服后 pg_dump 失败 -> 旧服务自动恢复、不留 COMPLETE 快照（C-D02）
e=$(setup_mock_env "dump-fail")
rc=0; MOCK_PG_DUMP_FAIL=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
complete_cnt=$(find "$e/ph/backup-fork" -name COMPLETE 2>/dev/null | wc -l | tr -d '[:space:]')
if [ "$rc" -ne 0 ] && [ "$(cat "$e/service.state")" = "active" ] && [ "$complete_cnt" -eq 0 ]; then
  pass "mock backup pg_dump failure restarts old service and leaves no COMPLETE snapshot"
else
  fail "mock backup pg_dump failure" "rc=$rc svc=$(cat "$e/service.state") complete=$complete_cnt"
fi

# 5e. 切换阶段 devbox2 替换失败 -> 自动回滚恢复旧版本并重启
e=$(setup_mock_env "switch-fail")
old_v=$(cat "$e/old.ver")
rc=0; MOCK_SSH_FAIL_MV=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
cur_v=$("$e/ph/bin/personad" --version)
if [ "$rc" -ne 0 ] && [ "$(cat "$e/service.state")" = "active" ] && [ "$cur_v" = "$old_v" ]; then
  pass "mock cutover failure automatically rolls back to old version ($old_v)"
else
  fail "mock cutover failure" "rc=$rc svc=$(cat "$e/service.state") cur=$cur_v want=$old_v"
fi

# 5f. 新版本健康检查超时失败 -> 自动回滚恢复旧版本（C-D08）
e=$(setup_mock_env "health-fail")
old_v=$(cat "$e/old.ver")
rc=0; MOCK_HEALTH_FAIL_NEW=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
cur_v=$("$e/ph/bin/personad" --version)
if [ "$rc" -ne 0 ] && [ "$(cat "$e/service.state")" = "active" ] && [ "$cur_v" = "$old_v" ] && grep -q 'rolled_back' "$e/out.txt"; then
  pass "mock health failure triggers bounded rollback to $old_v"
else
  fail "mock health failure" "rc=$rc svc=$(cat "$e/service.state") cur=$cur_v out=$(cat "$e/out.txt")"
fi

# 5g. 回滚阶段 pg_restore 失败 -> 服务保持停止，绝不误报回滚成功（C-D01）
e=$(setup_mock_env "restore-fail")
rc=0; MOCK_HEALTH_FAIL_NEW=1 MOCK_PG_RESTORE_FAIL=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
if [ "$rc" -ne 0 ] && [ "$(cat "$e/service.state")" = "stopped" ] && grep -q 'pg_restore 失败' "$e/out.txt"; then
  pass "mock pg_restore failure keeps service stopped and refuses false rollback success (C-D01)"
else
  fail "mock pg_restore failure" "rc=$rc svc=$(cat "$e/service.state") out=$(cat "$e/out.txt")"
fi

# 5h. 停服备份中途收到 SIGTERM -> 触发旧服务恢复
e=$(setup_mock_env "sigterm-backup")
rc=0; MOCK_SIGTERM_IN_DUMP=1 run_mock_deploy "$e" "$e/out.txt" --deploy --confirm-manual || rc=$?
if [ "$rc" -ne 0 ] && [ "$(cat "$e/service.state")" = "active" ]; then
  pass "mock SIGTERM during backup restores old service (rc=$rc)"
else
  fail "mock SIGTERM during backup" "rc=$rc svc=$(cat "$e/service.state") out=$(cat "$e/out.txt")"
fi

# 5i. 历史快照篡改 SHA256SUMS -> 停服前直接拒绝（systemctl stop=0！）（C-D05）
e="$TMP_ROOT/mock-deploy-ok"
bk_valid=$(ls -1d "$e/ph/backup-fork/"[0-9]* | head -n 1)
cp -a "$bk_valid" "$e/ph/backup-fork/tampered-bk"
echo "corrupted" >> "$e/ph/backup-fork/tampered-bk/version"
: > "$e/logs/systemctl.log"
rc=0; run_mock_deploy "$e" "$e/rb-bad.out" --rollback "$e/ph/backup-fork/tampered-bk" --confirm-manual || rc=$?
stop_calls=$(grep -c 'stop' "$e/logs/systemctl.log" || true)
if [ "$rc" -eq 1 ] && [ "$stop_calls" -eq 0 ] && grep -q 'SHA256SUMS' "$e/rb-bad.out"; then
  pass "mock tampered snapshot rejected pre-stop (systemctl stop=0)"
else
  fail "mock tampered snapshot" "rc=$rc stop_calls=$stop_calls out=$(cat "$e/rb-bad.out")"
fi

# 5j. 完整快照手工 --rollback -> 建 pre-rollback 恢复点、保留未知库不改名、成功恢复旧版本（C-D06/C-D07）
old_v=$(cat "$e/old.ver")
rc=0; MOCK_EXTRA_DB=1 run_mock_deploy "$e" "$e/rb-ok.out" --rollback "$bk_valid" --confirm-manual || rc=$?
cur_v=$("$e/ph/bin/personad" --version)
pre_rb_cnt=$(find "$e/ph/backup-fork" -maxdepth 1 -name 'pre-rollback-*' -type d | wc -l | tr -d '[:space:]')
if [ "$rc" -eq 0 ] && [ "$cur_v" = "$old_v" ] && [ "$pre_rb_cnt" -ge 1 ] && [ ! -f "$e/logs/pg_rename.log" ]; then
  pass "mock manual --rollback creates pre-rollback snapshot, preserves unknown DBs, restores $old_v (C-D06/C-D07)"
else
  fail "mock manual --rollback" "rc=$rc cur=$cur_v want=$old_v pre_rb=$pre_rb_cnt rename_exists=$([ -f "$e/logs/pg_rename.log" ] && echo yes || echo no)"
fi

echo "=== 6. E2E 脱敏剥离与多级子进程（正常退出 + SIGTERM）清理自测 ==="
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
        {"name": "confirm-openlark-send-messages", "executables": ["ol"], "action": "confirm"}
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
assert d["assistant"]["command_gate"]["rules"][0]["name"] == "confirm-openlark-send-messages", "command_gate rule lost"
PY
then
  pass "sanitize_manager_config strips secrets/machines and preserves rules (0600)"
else
  fail "sanitize_manager_config" "脱敏校验失败"
fi

# 6a. 正常 EXIT 多级子进程清理
rc=0
run_capture "$TMP_ROOT/cleanup.out" "$E2E_SCRIPT" --self-test-cleanup || rc=$?
assert_rc "e2e --self-test-cleanup (multi-level process tree)" 0 "$rc" "$(cat "$TMP_ROOT/cleanup.out")"
st_work=$(awk -F= '$1=="SELF_TEST_WORK"{print $2}' "$TMP_ROOT/cleanup.out")
st_gc=$(awk -F= '$1=="SELF_TEST_GRANDCHILD_PID"{print $2}' "$TMP_ROOT/cleanup.out")
if [ -n "$st_work" ] && [ ! -d "$st_work" ] && [ -n "$st_gc" ] && ! kill -0 "$st_gc" 2>/dev/null; then
  pass "e2e normal EXIT cleaned temp dir and grandchild pid=$st_gc"
else
  fail "e2e normal EXIT cleanup" "work=$st_work exists=$([ -d "$st_work" ] && echo yes || echo no) gc=$st_gc"
fi

# 6b. SIGTERM 中断多级子进程清理与退出码 143（C-E01 & C-T03）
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
  pass "e2e SIGTERM returned rc=143 and cleaned temp dir + grandchild pid=$sig_gc (C-E01)"
else
  fail "e2e SIGTERM cleanup" "rc=$sig_rc work=$sig_work gc=$sig_gc out=$(cat "$TMP_ROOT/cleanup-sig.out")"
fi

echo "=== 7. 生产 personad.service 有效状态零变化校验 (C-T04) ==="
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
