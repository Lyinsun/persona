# Persona 自有 Fork（`Lyinsun/persona`）维护与发布手册

本文档说明自有 Persona Fork 的分支模型、如何从上游 `nwverse/persona` 安全引入提交、如何运行 1:1 隔离 E2E 验活，以及如何手工部署与回滚现网。

---

## 1. 仓库与分支模型

本地仓库默认位于 `/data00/home/jiangyongtao.von/Code/persona-fork`。

### 远端配置

| 远端名 | URL | 权限约定 |
| --- | --- | --- |
| `origin` | `https://github.com/Lyinsun/persona.git` | 自有 Fork，允许 fetch 和 push；部署脚本强制白名单校验 fetch 与 push URL |
| `upstream` | `https://github.com/nwverse/persona.git` | 仅只读 fetch；push URL 必须设为 `DISABLED` |

检查并锁定 `upstream` 禁推：

```bash
cd /data00/home/jiangyongtao.von/Code/persona-fork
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
cd /data00/home/jiangyongtao.von/Code/persona-fork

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
cd /data00/home/jiangyongtao.von/Code/persona-fork
git checkout von/main
git merge --no-ff feat/cp-xxxx
git push origin von/main

# 6. 清理临时 worktree
git worktree remove /tmp/persona-cherrypick
```

---

## 3. 运行 1:1 隔离 E2E 验活（`scripts/fork-isolated-e2e.sh`）

脚本在 `/tmp/persona-fork-e2e-XXXXXX` 中启动完全隔离的临时 Postgres（优先本机 `initdb + postgres`，无本地二进制时回退一次性 `postgres:18-alpine` 容器，建 `persona_e2e` 与 `persona_e2e_gotest` 两个独立库）和随机 loopback 端口的 `personad hub`，绝不连接生产 Postgres（18661）、绝不监听 18660、绝不写 `~/.persona-hub`、绝不外发飞书消息。

### 常用命令

```bash
# 方式 A：自动编译当前仓库并跑隔离 E2E（默认只读脱敏复用现网 manager.json 规则）
./scripts/fork-isolated-e2e.sh

# 方式 B：验证 --build-only 产出的同一版本二进制（自动校验 BUILD_MANIFEST.json 与源码 SHA 一致）
./scripts/fork-isolated-e2e.sh \
  --binary ~/.local/state/persona-fork-deploy/build/<BUILD_ID>/personad \
  --strict-contracts

# 方式 C：不读现网 manager.json，使用内置 Fork 推荐配置，并导出 JSON 报告
./scripts/fork-isolated-e2e.sh --no-prod-config --json-report /tmp/e2e-report.json
```

### 验收表检查 ID 与判定规则

所有 Go 契约均通过 `go test -list` 探测精确测试函数并用 `go test -json` 统计顶层用例实际 `pass/fail/skip` 数（0 测试或存在 skip 均不判通过）：

| 检查 ID | 验证内容 | 默认模式（基线） | `--strict-contracts`（合入后强门禁） |
| --- | --- | --- | --- |
| `prod_isolation_guard` | 隔离端口不冲突 `18660/18661/18662`，读取有效数字 `MainPID`/`NRestarts` | 必过（读不到记 `UNVERIFIED` 导致失败） | 必过 |
| `binary_and_source_identity` | 二进制 `--version`、`SHA256`、`BUILD_MANIFEST.json` 与仓库 `HEAD` 一致 | 必过 | 必过 |
| `isolated_postgres` | 启动临时独立 Postgres 并创建双库 | 必过 | 必过 |
| `sanitized_manager_config` | 脱敏 `manager.json`（`0600`）无凭证/生产地址，保留 `command_gate` 规则 | 必过 | 必过 |
| `health_and_version` | `/api/v1/health` 实际 HTTP `200` + JSON 合法 + 版本一致 + `assistant` 上线 | 必过 | 必过 |
| `hub_update_auto_off` | 初始 `GET /api/v1/hub/update` 即为 `auto=false` + `PUT` HTTP 200 回读 `false` | 必过 | 必过 |
| `ext_upgrades_auto_off` | 记录空库初始 `GET` 状态 + `PUT /api/v1/extensions/-/upgrades {"auto":false}` HTTP 200 + 回读 `false` | 必过 | 必过 |
| `baseline_node_command_gate` | `./internal/node` 基线命令闸门与飞书闸门测试 | 必过 | 必过 |
| `baseline_assistant_decisions` | `./internal/assistant` 基线外部决策与重复问询测试 | 必过 | 必过 |
| `baseline_selfcheck` | `./internal/assistant/selfcheck` 基线自检测试 | 必过 | 必过 |
| `stream_a_feishu_allowlist` | 飞书白名单群放行与真人私聊拦截（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失或失败即 `FAIL` |
| `stream_a_which_ol_readonly` | `which ol` 只读探测零误杀（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失或失败即 `FAIL` |
| `stream_a_approval_card_preview` | 审批卡剥离 `<persona-*>` 与正文平铺（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失或失败即 `FAIL` |
| `stream_a_lark_self_dm` | 验证通过的飞书私发本人免确认（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失或失败即 `FAIL` |
| `stream_b_verbal_decided_30140` | 口头拍板「已拍板·执行中」与超时去重（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失或失败即 `FAIL` |
| `stream_b_question_guard` | 卡片问句原地保活（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失或失败即 `FAIL` |
| `stream_b_branch_ask_user` | 分支 `ask_user` 防骚扰路由（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失或失败即 `FAIL` |
| `stream_b_memory_md_bloat` | `MEMORY.md` 24 KiB 膨胀监控（`-race`） | 未合入记 `BASELINE-SKIP` | 缺失或失败即 `FAIL` |
| `isolated_resources_cleaned` | 确认隔离进程组与临时 Postgres/容器已完全退出 | 必过（残留返回非零） | 必过 |
| `prod_service_untouched` | 复核生产 `personad.service` 有效数字 `MainPID` 与 `NRestarts` 全程未变 | 必过 | 必过 |

---

## 4. 手工部署与回滚（`deploy/persona-fork-deploy.sh`）

### 安全闸门与退出码

| 退出码 | 含义 |
| --- | --- |
| `0` | 成功（`--dry-run` 表示全部必需预检均通过；`--deploy` / `--rollback` 表示服务已启动且 180 秒校验通过） |
| `1` | 构建失败、`--dry-run` 存在阻断项、部署失败（可能已自动回滚或保持停服等待人工介入）、或回滚失败 |
| `2` | 参数错误或非法选项组合（例如 `--deploy --skip-web`、互斥模式、非法 `--ref`） |
| `3` | Fork 远端 URL 白名单校验失败（`origin` fetch/push 未精确指向 GitHub `Lyinsun/persona`，Fail-Closed 拒跑） |
| `4` | 缺少 `--confirm-manual` 或检测到自动调度环境变量（`CRON_RUNNING` / `BOTMUX_AUTO` / `PERSONA_AUTO_TRIGGER`） |
| `129` / `130` / `143` | 收到 `HUP` / `INT` / `TERM` 信号（已按所处阶段执行对应清理或回滚） |

### 标准上线 4 步流程（锁定同一个精确提交 SHA，杜绝版本漂移）

```bash
cd /data00/home/jiangyongtao.von/Code/persona-fork

# 第 0 步：先拉取自有 Fork 最新代码，并锁定本次发布的精确提交 SHA
git fetch origin von/main
TARGET_SHA=$(git rev-parse origin/von/main)
echo "LOCKED TARGET_SHA=$TARGET_SHA"

# 第 1 步：只编译输出到隔离目录，生成 BUILD_MANIFEST.json 与 SHA256SUMS（不碰现网）
./deploy/persona-fork-deploy.sh --build-only --no-fetch --ref "$TARGET_SHA"

# 第 2 步：用刚编出的二进制跑 1:1 隔离 E2E（自动校验二进制与源码同 commit）
./scripts/fork-isolated-e2e.sh \
  --binary ~/.local/state/persona-fork-deploy/build/<BUILD_ID>/personad \
  --strict-contracts

# 第 3 步：执行 --dry-run 只读预检（检查 hub、节点在线、DB 迁移、devbox2 SSH、磁盘 >= 2 GiB；有阻断项返回 exit 1）
./deploy/persona-fork-deploy.sh --dry-run --no-fetch --ref "$TARGET_SHA"

# 第 4 步：人工确认后针对同一 TARGET_SHA 执行正式部署
./deploy/persona-fork-deploy.sh --deploy --confirm-manual --no-fetch --ref "$TARGET_SHA"
```

### 备份快照结构与回滚保证边界

每次 `--deploy` 停服后会在 `~/.persona-hub/backup-fork/<YYYYMMDD-HHMMSS>/` 生成版本化快照（默认保留最近 5 份带 `COMPLETE` 的时间戳快照，不自动删除 `pre-rollback-*` 恢复点）：

- 必需文件：`COMPLETE`、`MANIFEST.json`（`format_version: 1`）、`SHA256SUMS`、`version`、`commit`、`databases`、`dbs_backed`（至少含核心库 `persona`，如 `persona_manager` 存在则一并强制备份）、`personad`、`personad.devbox2`、`home.tgz`、`web.tgz`（若现网存在 `web/`），以及各业务库的 `<db>.dump`、`<db>.props`、`<db>.migrations`。
- **部署失败自动回滚**：
  - 停服备份阶段失败或收到信号 → 清理未完成快照，重启旧服务并验证旧版本；
  - 切换阶段失败、严格 180 秒校验超时或收到信号 → 停服并用本次快照还原 devbox2/devbox1 二进制、`web.tgz`、`home.tgz` 与业务数据库（`pg_restore --exit-on-error` 任一错误视为硬失败，且校验 `schema_migrations` 一致），再重启验证旧版本；
  - 若回滚过程中任一步失败（例如 `pg_restore` 失败或服务无法停稳）→ **脚本不会启动服务，也不报告回滚成功**，而是保持服务停止、记录 `RB_ERR` 并在日志/通知中给出备份路径，等待人工介入。

### 手工一键回滚到指定历史快照

手工回滚前会先校验目标快照的 `COMPLETE`、`MANIFEST.json`、`SHA256SUMS`、`tar -tzf` 与 `pg_restore -l`（任一不通过则在停服前直接拒绝）；停服后先在 `~/.persona-hub/backup-fork/pre-rollback-<TS>/` 建立当前状态的完整恢复点，再执行目标快照恢复；对快照之外已存在的未知数据库仅记日志告警、不自动改名。若回滚失败，会尝试自动恢复至 `pre-rollback-<TS>`；仍失败则保持停服并通知人工处理。

```bash
# 查看可用快照
ls -1 ~/.persona-hub/backup-fork/

# 执行手工回滚
./deploy/persona-fork-deploy.sh \
  --rollback ~/.persona-hub/backup-fork/<YYYYMMDD-HHMMSS> \
  --confirm-manual
```

### 日志、结果摘要与脚本自测

- 部署日志：`~/.local/state/persona-fork-deploy/deploy.log`
- 最近一次结果摘要：`~/.local/state/persona-fork-deploy/last-result.txt`（含 `phase`、`exit` 与非阻断 `WARN:` 项）
- 运行自动化脚本测试套（含隔离替身状态机测试）：

```bash
./scripts/test_fork_scripts.sh
```
