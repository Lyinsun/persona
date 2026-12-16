# Persona 自有 Fork（`Lyinsun/persona`）维护与发布手册

本文档说明自有 Persona Fork 的分支模型、如何从上游 `nwverse/persona` 安全引入提交、如何运行 1:1 隔离 E2E 验活，以及如何手工部署与回滚现网。

---

## 1. 仓库与分支模型

本地仓库默认由 `$FORK_REPO` 指定（例如 `export FORK_REPO="$HOME/Code/persona-fork"`）。

### 远端配置

| 远端名 | URL | 权限约定 |
| --- | --- | --- |
| `origin` | `https://github.com/Lyinsun/persona.git` | 自有 Fork，允许 fetch 和 push；部署脚本强制白名单校验 fetch 与 push URL |
| `upstream` | `https://github.com/nwverse/persona.git` | 仅只读 fetch；push URL 必须设为 `DISABLED` |

检查并锁定 `upstream` 禁推：

```bash
FORK_REPO="${PERSONA_FORK_REPO:-$HOME/Code/persona-fork}"
cd "$FORK_REPO"
git remote -v
git remote set-url --push upstream DISABLED
```

### 分支约定

| 分支 | 定位 | 操作规则 |
| --- | --- | --- |
| `main` | 上游 `nwverse/persona` 快照 | 只做快进同步，不直接开发，不作为现网部署源 |
| `baseline/devbox1-20261210` | 2026-12-10 冻结基线（`3b2067847a`） | 永久保留作历史参照，禁止重写或删除 |
| `von/main` | 自有维护主干 | 唯一允许面向现网编译和手工部署的主干分支 |
| `feat/*` | 临时特性分支（配合 `git worktree`） | 在独立 worktree 开发、跑完单测与 CR 后合入 `von/main` |

---

## 2. 如何安全引入上游提交（`fetch` + `cherry-pick`）

禁止直接用 `git merge upstream/main` 整仓覆盖 `von/main`，禁止任何 cron 或 BotMux 自动更新现网。引入上游单个功能按以下流程执行：

```bash
FORK_REPO="${PERSONA_FORK_REPO:-$HOME/Code/persona-fork}"
cd "$FORK_REPO"

# 1. 只读拉取上游最新提交
git fetch upstream

# 2. 基于 von/main 建立独立 worktree 与特性分支
git worktree add /tmp/persona-cherrypick -b feat/cp-xxxx von/main
cd /tmp/persona-cherrypick

# 3. 带原始 SHA 记录 cherry-pick（如有冲突手工解决）
git cherry-pick -x <upstream_commit_sha>

# 4. 在 worktree 内跑受影响 Go 包 -race 单测与隔离 E2E
(cd server && go test -race ./internal/node/... ./internal/assistant/...)
./scripts/fork-isolated-e2e.sh --strict-contracts

# 5. 验证全绿后合入 von/main 并推送到自有 Fork origin
cd "$FORK_REPO"
git checkout von/main
git merge --no-ff feat/cp-xxxx
git push origin von/main

# 6. 清理临时 worktree
git worktree remove /tmp/persona-cherrypick
```

---

## 3. 运行 1:1 隔离 E2E 验活（`scripts/fork-isolated-e2e.sh`）

脚本在 `/tmp/persona-fork-e2e-XXXXXX` 中启动完全隔离的临时 Postgres（优先本机 `initdb + postgres`，无本地二进制时回退一次性 `postgres:18-alpine` 容器，建 `persona_e2e` 与 `persona_e2e_gotest` 两个独立库）和随机 loopback 端口的 `personad hub`。隔离进程以及全部 Go 契约探测（`go test -list`）和执行（`go test -json`）均通过 `env -i` 统一运行在临时 `HOME` / `PERSONA_HOME` / `TMPDIR` / `PERSONA_TEST_DATABASE_URL` 环境中，绝不连接生产 Postgres（18661）、绝不监听 18660、绝不写 `~/.persona-hub`、绝不外发飞书消息。

### 常用命令

```bash
# 方式 A：自动编译当前仓库并跑隔离 E2E（默认只读脱敏复用现网 manager.json 规则）
./scripts/fork-isolated-e2e.sh

# 方式 B：验证 --build-only 产出的二进制（强制要求配套合法 BUILD_MANIFEST.json，并与 --repo HEAD 40位 commit 一致）
./scripts/fork-isolated-e2e.sh \
  --repo /tmp/persona-e2e-wt \
  --binary ~/.local/state/persona-fork-deploy/build/<BUILD_ID>/personad \
  --strict-contracts

# 方式 C：不读现网 manager.json，使用内置 Fork 推荐配置，并导出 JSON 报告
./scripts/fork-isolated-e2e.sh --no-prod-config --json-report /tmp/e2e-report.json
```

> 说明：`--strict-contracts` 与 `--skip-go-contracts` 严格互斥，同时传入会立即返回退出码 `2`。

### 验收表检查 ID（共 21 项）与判定规则

所有 Go 业务契约均先通过隔离环境下的 `go test -list` 取得枚举集合，再用 `go test -json` 核对顶层通过集合与枚举集合逐名一致，且所有顶层测试与子测试均满足 `fail=0` 且 `skip=0`：

| 检查 ID | 验证内容 | 默认模式（基线） | `--strict-contracts`（合入后强门禁） |
| --- | --- | --- | --- |
| `prod_isolation_guard` | 隔离端口不冲突 `18660/18661/18662`，读取有效正整数 `MainPID` 与非负 `NRestarts` | 必过（读不到记 `UNVERIFIED` 失败） | 必过 |
| `binary_and_source_identity` | 外部 `--binary` 强制校验 `BUILD_MANIFEST.json`（`format_version=1`、`SHA256`、`version` 与 40 位 `commit == REPO HEAD`） | 必过 | 必过 |
| `isolated_postgres` | 启动临时独立 Postgres 并创建 `persona_e2e` 与 `persona_e2e_gotest` 双库 | 必过 | 必过 |
| `sanitized_manager_config` | 脱敏 `manager.json`（`0600`）无凭证/生产地址，保留 `command_gate` 规则 | 必过 | 必过 |
| `health_and_version` | `/api/v1/health` 实际 HTTP `200` + JSON 合法 + 版本一致 + `assistant` 上线 | 必过 | 必过 |
| `hub_update_auto_off` | 初始 `GET /api/v1/hub/update` 为 `auto=false` + `PUT` HTTP 200 回读 `false` | 必过 | 必过 |
| `ext_upgrades_auto_off` | 记录空库初始 `GET` 状态 + `PUT /api/v1/extensions/-/upgrades {"auto":false}` HTTP 200 + 回读 `false` | 必过 | 必过 |
| `baseline_node_command_gate` | `./internal/node` 基线命令闸门与飞书闸门测试 | 必过 | 必过 |
| `baseline_assistant_decisions` | `./internal/assistant` 基线外部决策与重复问询测试 | 必过 | 必过 |
| `baseline_selfcheck` | `./internal/assistant/selfcheck` 基线自检测试 | 必过 | 必过 |
| `stream_a_feishu_allowlist` | 飞书白名单群放行与真人私聊拦截（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失/跳过/失败即 `FAIL` |
| `stream_a_which_ol_readonly` | `which ol` 只读探测零误杀（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失/跳过/失败即 `FAIL` |
| `stream_a_approval_card_preview` | 审批卡剥离 `<persona-*>` 与正文平铺（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失/跳过/失败即 `FAIL` |
| `stream_a_lark_self_dm` | 验证通过的飞书私发本人免确认（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失/跳过/失败即 `FAIL` |
| `stream_b_verbal_decided_30140` | 口头拍板「已拍板·执行中」（`#30140`，`-race`） | 未合入记 `BASELINE-SKIP` | 缺失/跳过/失败即 `FAIL` |
| `stream_b_ask_todo_expiry_dedup` | `ask_user` 超时过期与合并去重（`#30140`，`-race`） | 未合入记 `BASELINE-SKIP` | 缺失/跳过/失败即 `FAIL` |
| `stream_b_question_guard` | 卡片问句原地保活（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失/跳过/失败即 `FAIL` |
| `stream_b_branch_ask_user` | 分支 `ask_user` 防骚扰路由（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失/跳过/失败即 `FAIL` |
| `stream_b_memory_md_bloat` | `MEMORY.md` 24 KiB 膨胀监控（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失/跳过/失败即 `FAIL` |
| `isolated_resources_cleaned` | 核验隔离进程组、本地 PG（保存 PID）或 Docker 容器彻底退出（查询失败也报 FAIL） | 必过 | 必过 |
| `prod_service_untouched` | 复核生产 `personad.service` 有效正整数 `MainPID` 与 `NRestarts` 全程未变 | 必过 | 必过 |

---

## 4. 手工部署与回滚（`deploy/persona-fork-deploy.sh`）

### 安全闸门、并发锁与退出码

- **仓库白名单**：`origin` 的 fetch 与 push URL 必须精确匹配 GitHub `Lyinsun/persona`，否则 `exit 3`。
- **手动触发闸门**：`--deploy` 与 `--rollback` 必须显式传 `--confirm-manual`，且禁止在 `CRON_RUNNING` / `BOTMUX_AUTO` / `PERSONA_AUTO_TRIGGER` 环境下执行，否则 `exit 4`。
- **双层排他锁**：所有操作共享 worktree 的模式（`--build-only` / `--dry-run` / `--deploy`）共享同一把按 worktree 真实路径绑定的排他锁；`--deploy` 与 `--rollback` 另持有按目标 `PERSONA_HOME` 路径绑定的目标锁。

| 退出码 | 含义 |
| --- | --- |
| `0` | 成功（`--build-only` 产出校验通过；`--dry-run` 全部必需预检通过；`--deploy` 与 `--rollback` 启动后严格 180 秒单调窗口内全部校验通过；若运行中提交与目标提交一致且未传 `--force`，`--deploy` 也会直接返回 `0` 且不重启） |
| `1` | 构建失败、`--dry-run` 存在阻断项、停服无法确认、部署失败（已自动回滚或终态停服等待人工介入）、或回滚失败 |
| `2` | 参数错误或非法选项组合（如 `--deploy --skip-web`、互斥模式、非法 `--ref`） |
| `3` | Fork 远端 URL 白名单校验失败（Fail-Closed） |
| `4` | 缺少 `--confirm-manual` 或检测到自动调度环境变量 |
| `129` / `130` / `143` | 收到 `HUP` / `INT` / `TERM` 信号并完成对应阶段清理/恢复后按对应信号码退出（在初次停服登记与数据库/文件恢复及验活保护区内信号会被暂存，保护区到达一致终态后统一消费并按信号退出） |

### 标准上线 4 步流程（二进制与 E2E 源码同步锁定至同一 `TARGET_SHA`）

```bash
FORK_REPO="${PERSONA_FORK_REPO:-$HOME/Code/persona-fork}"
cd "$FORK_REPO"

# 第 0 步：拉取自有 Fork 最新代码，锁定精确提交 SHA，并建立同提交独立只读验收 worktree
git fetch origin von/main
TARGET_SHA=$(git rev-parse origin/von/main)
git worktree add --detach /tmp/persona-e2e-wt "$TARGET_SHA"

# 第 1 步：只编译输出到隔离目录，生成 BUILD_MANIFEST.json 与 SHA256SUMS（不碰现网）
./deploy/persona-fork-deploy.sh --build-only --no-fetch --ref "$TARGET_SHA"

# 第 2 步：在锁定到同一 TARGET_SHA 的验收 worktree 上跑 1:1 隔离 E2E 强门禁
./scripts/fork-isolated-e2e.sh \
  --repo /tmp/persona-e2e-wt \
  --binary ~/.local/state/persona-fork-deploy/build/<BUILD_ID>/personad \
  --strict-contracts
git worktree remove /tmp/persona-e2e-wt

# 第 3 步：执行 --dry-run 只读预检（需显式传入 --machines 或设置 PERSONA_MACHINES，核验 hub HTTP 200、节点在线、DB 迁移、devbox2 SSH、web 目录与磁盘 >= 2 GiB）
./deploy/persona-fork-deploy.sh --dry-run --no-fetch --ref "$TARGET_SHA" --machines "<local_node_id> <remote_node_id>"

# 第 4 步：人工确认后针对同一 TARGET_SHA 执行正式部署
./deploy/persona-fork-deploy.sh --deploy --confirm-manual --no-fetch --ref "$TARGET_SHA" --machines "<local_node_id> <remote_node_id>"
```

### 版本化快照结构与真实回滚语义

每次 `--deploy` 确认停服（要求 `systemctl stop` 返回 `0` 且 `personad.socket` 与 `personad.service` 均为 `STOPPED`）后，会在 `~/.persona-hub/backup-fork/<YYYYMMDD-HHMMSS>/` 创建快照；先使用同一校验函数完成全部组件与 `sha256sum --strict -c` 64 位摘要自验，**自验通过后才原子发布 `COMPLETE` 标记**（默认保留最近 5 份带 `COMPLETE` 的时间戳快照，不自动删除 `pre-rollback-*`）：

- **全部强制必需文件**：`COMPLETE`、`MANIFEST.json`（`format_version: 1`、`has_web: true`）、`SHA256SUMS`（覆盖全部组件与 `MANIFEST.json`，一不多一不少）、`version`、`commit`、`databases`、`dbs_backed`（与 `MANIFEST.json` 集合一致，必含核心库 `persona`）、`personad`、`personad.devbox2`、`home.tgz`、`web.tgz`，以及各业务库的 `<db>.dump`、`<db>.props`、`<db>.migrations`。
- **部署失败处理**：
  - 停服无法确认 → 立即中止，绝不进入备份、文件替换或数据库操作；
  - 停服备份阶段失败或中断 → 清理未完成快照，重启旧服务并验证；
  - 切换阶段失败（先登记网页恢复责任再动目录，无中断窗口）、严格 180 秒单调时间验活超时（含 `/api/v1/health` 与 `/api/v1/machines` HTTP 200 强校验）或中断 → 从本次快照恢复 devbox2/devbox1 二进制、`web.tgz`、`home.tgz` 与业务数据库（`pg_restore --exit-on-error` 失败计为硬错误并校验 `schema_migrations`）；
  - 若回滚恢复失败或回滚启动后验证再次失败 → 显式再次停服并核验真实服务状态，如实报告「服务已确认停止」或「服务状态未知或仍在运行，需立即人工核验」，绝不虚报终态。

### 手工回滚到指定历史快照

手工回滚在停服前执行全量快照校验（缺任一必需组件、`web.tgz`、`SHA256SUMS` 缺条目或内容损坏均直接拒绝，不执行停服）；确认停服后先在 `~/.persona-hub/backup-fork/pre-rollback-<TS>-<PID>/` 创建当前状态完整恢复点，再恢复目标快照；对快照外未知数据库仅记日志告警、不自动改名。若目标快照在写入前复检即被拒绝（未改动任何文件或数据库），则直接重启并验证原服务，不执行破坏性数据库重建；若在写入开始后失败，则自动尝试恢复至 `pre-rollback-<TS>-<PID>`；若重启原服务或恢复点回退仍失败，则显式再次停服并如实报告服务状态等待人工处理。

```bash
# 查看可用快照
ls -1 ~/.persona-hub/backup-fork/

# 执行手工回滚（必须显式指定 --machines 或设置 PERSONA_MACHINES）
./deploy/persona-fork-deploy.sh \
  --rollback ~/.persona-hub/backup-fork/<YYYYMMDD-HHMMSS> \
  --machines "<local_node_id> <remote_node_id>" \
  --confirm-manual
```

### 日志、结果摘要与脚本自测

- 部署日志：`~/.local/state/persona-fork-deploy/deploy.log`
- 最近一次结果摘要：`~/.local/state/persona-fork-deploy/last-result.txt`
- 运行全隔离自动化测试套（含状态机替身与二次故障回归测试）：

```bash
./scripts/test_fork_scripts.sh
```
