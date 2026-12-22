# Persona Fork 推荐配置参考

本文档汇总 T82（Stream A：闸门与白名单治理；Stream B：卡片问句保活、分支防骚扰、口头拍板与 `MEMORY.md` 膨胀审计）合入 `von/main` 后，面向单机部署环境的推荐配置片段。

> [!IMPORTANT]
> 本文档中的所有 ID、地址、管理器名和路径占位符均为**脱敏示例**，不含任何真实密钥、Token、会话 ID 或用户标识。启用前请按本机实际对象替换 `<...>` 占位符，并与现有 `<PERSONA_HOME>/managers/<YOUR_MANAGER_NAME>/manager.json` 增量合并，切勿直接整文件覆盖。

---

## 1. `manager.json` 推荐增量片段

位置：`<PERSONA_HOME>/managers/<YOUR_MANAGER_NAME>/manager.json`（修改后需保持权限 `0600`，仅管理员可编辑）。

所有新增闸门策略均为 **Opt-in（默认关闭）**，未配置时保持与上游一致的最严默认行为；硬性安全红线（凭证路径、显式 `deny`/`confirm` 规则、破坏性/撤回/改权限/建群/公开分享操作、多目标或批量发送、Inbox 外发边界）永远不会被白名单绕过。

> [!CAUTION]
> 下方 `connector_gate` 条目同时包含 `"action": "*"` 与 `"decision": "allow"`，其放行范围完全由同对象的 `feishu_allow_targets` 收敛。**回滚或停用该白名单时，必须删除整条 `connector_gate` 规则对象**——切勿仅删除 `feishu_allow_targets` 而保留 `"action": "*"` + `"decision": "allow"`，否则该条目会退化为普通通配放行规则！

```json
{
  "connector_gate": [
    {
      "connector": "lark",
      "action": "*",
      "decision": "allow",
      "feishu_allow_targets": {
        "conversation_ids": [
          "<YOUR_ALLOWLISTED_GROUP_OR_BOT_CHAT_ID>"
        ],
        "open_ids": [
          "<YOUR_ALLOWLISTED_OPEN_ID>"
        ],
        "bot_ids": [
          "<YOUR_ALLOWLISTED_BOT_ID>"
        ],
        "allow_docs_write": true
      }
    }
  ],
  "assistant": {
    "branch_default_permission_mode": "bypassPermissions",
    "approval_mirror_exclude_internal": true,
    "auto_approve_todo_complete": true,
    "command_gate": {
      "allow_local_download_paths": true,
      "relax_non_gated_bypass_scripts": true,
      "allow_inbox_local_readonly_bash": true,
      "relax_ambiguous_script_gate": true,
      "disable_builtin_rules": false,
      "disabled_builtin_rules": [],
      "allowlist_overrides_confirm_rules": true,
      "feishu_allow_targets": {
        "conversation_ids": [
          "<YOUR_ALLOWLISTED_GROUP_OR_BOT_CHAT_ID>"
        ],
        "open_ids": [],
        "bot_ids": [],
        "allow_docs_write": true
      },
      "rules": [
        {
          "name": "confirm-ol-send-messages",
          "executables": ["ol", "ol.sh"],
          "regex": "(?i)(?:^|[\\s;&|('\"])(?:[^\\s;&|'\"()]*/)?ol(?:\\.sh)?\\s+(?:POST|PUT|PATCH|DELETE)\\s+['\"]?/(?:conversations/[^/\\s'\"]+/(?:messages|encrypted-messages|files|images|videos|audios|stickers|scheduled-messages|location)|messages|threads)(?:[\\s'\"?;&|)/]|$)",
          "action": "confirm",
          "reason": "Sending Feishu messages via ol CLI requires confirmation"
        },
        {
          "name": "confirm-lark-cli-im-outbound",
          "prefix": ["lark-cli", "im"],
          "regex": "(?:^|\\s)(?:\\+messages-send|\\+messages-reply|messages/(?:forward|merge_forward|urgent|delete)|threads/forward|reactions)(?:\\s|$|[;&|)'\"])",
          "action": "confirm",
          "reason": "Sending Feishu messages via lark-cli requires confirmation"
        }
      ]
    }
  }
}
```

### 字段说明与约束（`manager.json`）

| 字段路径 | 类型 / 取值 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `connector_gate[].feishu_allow_targets` | `object`（仅限飞书类 `connector` + `decision: "allow"`） | 未设置 | 结构化精确白名单：`conversation_ids`、`open_ids`、`bot_ids` 三桶严格隔离、禁止通配符或 shell 元字符；`allow_docs_write` 仅放行非破坏性文档/Wiki/表格/Base 内容写入，权限/删除/外部分享/私聊真人仍 Fail-Closed 拦截 |
| `assistant.command_gate.feishu_allow_targets` | `object` | `null` | Node 侧飞书命令闸门（`ol` / `lark-cli`）结构化白名单，语义与 `connector_gate[].feishu_allow_targets` 一致。直接带目标的路由支持 `POST /conversations/<id>/messages`、`POST /conversations/<id>/messages/<mid>/replies\|reply`、`POST /open-apis/im/v1/messages`、`lark-cli im +messages-send`；回复/话题路由支持 `POST /messages/<mid>/replies`、`POST /messages/<mid>/reply`、`POST /threads/<tid>/messages`、`POST /threads/<tid>/replies`、`POST /open-apis/im/v1/messages/<mid>/reply` 与 `lark-cli im +messages-reply`（经受控只读 `GET` 归属解析且按账号严格绑定；默认在无冲突 `confirm` 规则阻断时即可生效，若同时配置了飞书外发 `confirm` 规则需另开 `allowlist_overrides_confirm_rules`） |
| `assistant.command_gate.allowlist_overrides_confirm_rules` | `bool` | `false` | Opt-in 穿透开关：开启后受保护的飞书外发 `confirm` 规则在 `bypassPermissions` 下也不再被 Full access 盲放行，仅当命令静态 AST 无变量展开、纯受控飞书调用、命中的全部 tightening 自定义规则均为飞书作用域 `confirm`（绝无任何 `deny` 或非飞书 `confirm` 规则，含被前置 `confirm` 遮蔽的 connector `deny`），且**全部**待确认飞书调用均经严格核验命中 `feishu_allow_targets` 或同身份 `lark-cli --as user` `lark_self_dm_auto_approve`（HTTP `ol` 私发本人请显式写入 `feishu_allow_targets.conversation_ids`）时，才穿透放行并签发绑定当前配置代次及 Relay 路由/凭据摘要的代理/CLI grant；其他群、他人私聊、解析失败/超时、混发、`dd`/`mkfs` 与 `deny` 规则一律 Fail-Closed 保持拦截 |
| `assistant.command_gate.allow_replies_past_rules` | `string[]`（`rules` 里 `confirm` 规则的 `name`） | `[]` | 完全访问（`bypassPermissions`）下，单独一条 `[timeout N] ol POST /messages/<id>/replies '<JSON>'` 如果只命中这里点名的确认规则，就先只读查询该消息所在会话，确认在 `feishu_allow_targets.conversation_ids` 里（`connector_gate[].feishu_allow_targets` 里的同样算数）才免确认。命中 `rules` 里任何没点名的规则都照旧询问（`connector_gate` 和扩展 `gate.json` 的 `confirm` 不算：完全访问下它们本来就不弹卡；它们的 `deny` 始终生效），所以只点名管“发到哪里”的规则，不要点名管“说了什么”的规则。输出只能接 `2>&1`、`2>/dev/null` 和只读管道的 `head`/`tail`/`jq`/`cut`/`wc`。查不到、超时、返回不完整、其他会话或其他写法照旧询问。只增加放行，不会让任何命令多弹卡。名字对不上时只是不生效、照旧弹卡，改规则名时要一起改；`deny` 规则点名也不会放行。旧开关 `allowlist_overrides_confirm_rules` 打开时仍会压过管正文的规则，和本字段无关 |
| `assistant.command_gate.relax_ambiguous_script_gate` | `bool` | `false` | 放行经 AST 严格判定为只读探测的命令（如 `which ol lark-cli`），消除 `script_unknown` 误杀；任何写操作或非透明解释器仍维持拦截 |
| `assistant.command_gate.disable_builtin_rules` | `bool` | `false` | 关闭非红线的内置启发式路径拦截规则，仅按 `rules` 显式列表放行/拦截（硬红线始终生效）；建议按需先通过 `disabled_builtin_rules` 精细禁用单个规则 |
| `assistant.command_gate.disabled_builtin_rules` | `string[]`（最多 64 项） | `[]` | 按规则 ID 精准关闭指定非红线内置规则 |
| `assistant.branch_default_permission_mode` | `""` \| `"default"` \| `"plan"` \| `"bypassPermissions"` | `""` | 非主会话（分支会话）新建时的默认权限模式，不影响主会话或显式指定的模式；当 `PUT /api/v1/assistant` 传入空串 `""` 时会回退继承此处配置，若两处均为空则继续回退到通用 `default_permission_mode`（未配置时默认为 `"bypassPermissions"`） |
| `assistant.approval_mirror_exclude_internal` | `bool` | `false` | 审批镜像到主会话时自动过滤内部自管理类工具（如 `schedule_*`、`todo_*`、`agent_*`、`task_*`、`kb_update`、`watch_source`、`persona_settings`），仅保留文件编辑与对外写入审批 |
| `assistant.auto_approve_todo_complete` | `bool` | `false` | Opt-in 开关：允许主对话、受权主管或任务所属对话调用 `todo_complete` 关闭带 Agent 的任务时跳过手机确认卡；仍严格保留 `todo_delete` 永久删除确认红线、`concern` 专属汇报规则以及隐私/健康空间与不可信会话边界 |
| `allow_local_extension_open_url` | `bool`（顶层 `manager.json` 字段） | `false` | Opt-in 开关（T98，配合 `hub.json` 的 `security.extension_self_url_sign` 使用）：允许扩展 UI 动作返回的 `open_url` 在非 HTTPS 本地/内网 Hub 场景下打开**同源相对路径 `/api/v1/...`** 或 **本 Hub 受控 `http://` 源站（匹配管理器 `HubURL`、`hub.json` 的 `listen` 端口及其回环别名 `localhost` / `127.0.0.0/8` / `::1`，或显式 `http://` `public_url` 及其反代路径前缀）** 且路径属于该扩展自身路由、并携带短效 `?sig=v1.<claims>.<mac>` 的页面（用于 `lead-workbench 0.4.0` 等内置只读网页看板在纯本地/内网 HTTP Hub 上一键打开）。默认 `false` 保持 HTTPS-only（并同步收紧 HTTPS 校验以拒绝 userinfo `@`、反斜杠 `\`、空白与控制字符，与 Web 端 `isHttps` 对齐）；生产环境推荐给工作台配置 HTTPS `kanban_base_url` 而无需开启此项。即使开启，也绝不放行任意外站 `http://`、本机其他端口、其他扩展路由、Hub 核心/管理端/鉴权路由、带 `?token=` 的链接，以及 `javascript:`/`data:`/`file:` 等非 http(s) 协议（最终路由归属以 Hub 侧 `extOwnsSignedTarget` 为准，Web 端亦要求与当前页面严格同源） |
| `machines[].auto_confirm_model_switch`（位于 `hub.json` 或托管机器列表所在 `manager.json` 的 `machines[]`） | `bool` | `false` | Opt-in 开关（T93，**仅适用于无人值守/非本地人机同时抢键盘的 Claude Code 终端会话**）：仅在 `POST /api/v1/sessions/{mid}/{sid}/modes` 主动发送 `/model <target>` 且会话处于空闲态时生效。检测到缓存失效引发的 `Switch model?` 确认弹窗，并严格校验标题、缓存正文与目标模型名、光标在选项 `1.`、选项 `1.` 精确匹配 `<target>`、选项 `2.` 为取消项、无命令/警告/风险标记，且紧邻发送前复核无活动远程终端控制（含 `terminal.input`/点击/鼠标串行互斥）、pane 身份、空闲态与屏幕修订号完全一致后，最多发送一次 `Enter` 确认并等待弹窗关闭与本次新切换证据生效；若存在活动远程终端控制则直接跳过自动确认与取消，绝不抢占远程终端；模型名不匹配、发送异常或超时滞留时先复核仍是 `Switch model?` 再尝试发送 `Esc` 并复读验证关闭（未验证关闭绝不宣称“已取消”）；任何非 `Switch model?` 弹窗（权限审批、删文件、信任目录等）一律 Fail-Closed 拒绝且不发送任何按键。**注意：底层 TTY/PTY 宿主（herdr/orca/tmux）不提供跨本地键盘的内核级 CAS 原子锁，故默认关闭。修改磁盘配置后必须重启实际持有 `machines[]` 列表的 Hub 或 Manager 进程，再等待节点重连接收新 `node.configure` 生效（仅节点重连不会重新读取磁盘文件）** |

### `hub.json` 扩展自签安全开关（T98）

位置：`<PERSONA_HOME>/hub.json` 的 `security` 段（与现有 `hub.json` 增量合并，权限保持 `0600`）：

```json
{
  "security": {
    "extension_self_url_sign": [
      "lead-workbench"
    ]
  }
}
```

| 字段路径 | 类型 / 取值 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `security.extension_self_url_sign` | `string[]`（精确规范扩展 ID 白名单，拒绝通配符 `"*"`） | `[]`（全部禁用） | Opt-in 开关（T98）：仅允许名单中的扩展使用自身 `pext_` 凭据调用 `POST /api/v1/auth/url-sign`，为**本扩展自身**已声明的只读 `GET`/`HEAD` 路由铸造 5 分钟短效 `?sig=v1.` 链接（`claims` 不携带任何 Hub API scope，且 `pext_` 哈希经 Hub 密钥盲化，Hub 重启或扩展停用/撤销即立刻失效）。Hub 对所有经扩展自签链接返回的响应**强制覆盖**隔离安全头：`Content-Security-Policy: sandbox allow-scripts; default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:; connect-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'`（**绝不含 `allow-same-origin`**，防止同源脚本读取 `localStorage["persona.token"]` 或 Cookie）、`X-Content-Type-Options: nosniff`、`Referrer-Policy: no-referrer`、`Cross-Origin-Opener-Policy: same-origin` 与 `Cache-Control: private, no-store`。未配置或为空数组时，扩展自签的签发与验签均完全关闭，保持与上游一致的拒绝行为 |

---

## 2. `PUT /api/v1/assistant` 推荐配置片段

可通过管理端设置页（Settings v2 -> Safety & Permissions）或带管理员鉴权及显式管理器标识（请求头 `X-Persona-Manager` 或查询参数 `?manager=`）的 `PUT /api/v1/assistant` 写入（以下为脱敏示例请求体）：

```bash
# 示例调用（请自行从本机 hub.json 安全读取认证凭证，切勿将 token 写入历史或文档）
# 注意：包含 Stream B 管理器级字段时必须携带 X-Persona-Manager（或 ?manager=...），否则服务端返回 HTTP 400（code: "bad_request"，消息键 manager_required）
curl -fsS -X PUT "http://127.0.0.1:18660/api/v1/assistant" \
  -H "Authorization: Bearer <YOUR_HUB_TOKEN>" \
  -H "X-Persona-Manager: <YOUR_MANAGER_NAME>" \
  -H "Content-Type: application/json" \
  -d '{
    "approval_inline_preview": true,
    "approval_inline_preview_max_chars": 8000,
    "lark_self_dm_auto_approve": true,
    "approval_mirror_exclude_internal": true,
    "auto_approve_todo_complete": true,
    "branch_default_permission_mode": "bypassPermissions",
    "preserve_question_replies": true,
    "branch_ask_user_mode": "route_to_main",
    "branch_ask_user_guidance": "非阻塞澄清请先在主会话汇总，仅在真正需要主人拍板或外部审批时再打断。",
    "allow_oral_outside_decision_settle": true,
    "ask_todo_ttl_hours": 48,
    "ask_todo_close_on_progress": true,
    "ask_todo_supersede_same_root": true
  }'
```

### 字段说明与约束（`PUT /api/v1/assistant`）

| 字段名 | 类型 / 校验范围 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `approval_inline_preview` | `bool` | `true` | 外发消息审批卡片首屏剥离 `<persona-*>` 协议标签并直接平铺目标对象与正文预览；默认开启，显式设为 `false` 才会关闭预览 |
| `approval_inline_preview_max_chars` | `int`（Go API 接受 `0` 重置为默认 `8000`，或 `200`–`16000`；Web 输入框范围 `200`–`16000`） | `8000` | 首屏平铺预览正文的最大字符（rune）数 |
| `lark_self_dm_auto_approve` | `bool` | `false` | 仅对经严格身份核验的「1:1 飞书私发本人」免确认放行；任何他人私聊、群聊、校验失败或无法确认接收方均 Fail-Closed 回落人工审批卡 |
| `approval_mirror_exclude_internal` | `bool` | `false` | 运行时开关：过滤内部自管理类工具的主会话审批镜像（未显式覆盖 `approval_mirror_tools` 时生效） |
| `auto_approve_todo_complete` | `bool`（可传 `null` 清除覆盖恢复继承 `manager.json`） | `false` | 运行时开关（写入时必须携带 `X-Persona-Manager` 或 `?manager=`）：开启后受权对话调用 `todo_complete` 关闭带 Agent 的任务时免弹手机确认卡；绝不放开 `todo_delete` 永久删除、`concern` 汇报规则或隐私空间/不可信会话 |
| `branch_default_permission_mode` | `""` \| `"default"` \| `"plan"` \| `"bypassPermissions"` | `""` | 运行时覆盖分支会话默认权限模式；传入空串 `""` 时依次回退继承 `manager.json` 的 `assistant.branch_default_permission_mode` 与通用 `default_permission_mode`（后者未设置时仍可能回退为 `"bypassPermissions"`），因此如需确保退出自动放行必须显式设为 `"default"` |
| `preserve_question_replies` | `bool` | `false` | 卡片问句原地保活：用户在审批/决策卡片下回复疑问句（如「为什么改这里？」）时，仅记录问题并原卡保活，不误触发默认选项或提前关闭卡片 |
| `branch_ask_user_mode` | `"owner_direct"` \| `"route_to_main"` | `"owner_direct"` | 分支会话 `ask_user` 防骚扰路由；设为 `"route_to_main"` 后，分支 `ask_user` 不再直接推送阻塞式手机卡片或创建 `todo_ask_*`，改为向主会话路由非阻塞摘要收敛 |
| `branch_ask_user_guidance` | `string`（最多 600 字符，空串清空） | 未设置 | `branch_ask_user_mode="route_to_main"` 时返回给分支会话的自定义收敛指引 |
| `allow_oral_outside_decision_settle` | `bool` | `false` | 启用口头拍板「已拍板·执行中」（PR `#30140`）：仅当主会话主人文字明确命中精确选项时将外部决策流转至执行中状态并离开 Needs you |
| `ask_todo_ttl_hours` | `int`（`0`–`720`，`0` 表示关闭） | `0` | 问询类待办超时自动关闭小时数（推荐 `48`） |
| `ask_todo_close_on_progress` | `bool` | `false` | 关联会话继续推进后自动收敛已过时的问询待办 |
| `ask_todo_supersede_same_root` | `bool` | `false` | 同一根任务产生新问询时自动替代旧问询，避免重复卡片堆积 |

---

## 3. `MEMORY.md` 膨胀监控与安全回滚

- **自动只读审计（无须额外配置开关）**：自检模块（`internal/assistant/selfcheck` 与 node `assistant.memory.audit`）以只读、防 symlink 逃逸、防 FIFO 阻塞方式审计记忆目录，在超过 24 KiB 水位或存在孤立文件时输出告警，绝不自动删除或篡改用户记忆文件。
- **安全回滚步骤（务必逐项完整清理并重启生效）**：
  1. **回滚 `PUT /api/v1/assistant`**：携带 `X-Persona-Manager: <YOUR_MANAGER_NAME>` 将配置显式恢复：
     - `lark_self_dm_auto_approve: false`、`approval_mirror_exclude_internal: false`、`auto_approve_todo_complete: false`、`preserve_question_replies: false`、`allow_oral_outside_decision_settle: false`、`ask_todo_close_on_progress: false`、`ask_todo_supersede_same_root: false`；
     - `branch_ask_user_mode: "owner_direct"`、`branch_ask_user_guidance: ""`、`ask_todo_ttl_hours: 0`；
     - 显式写入 `approval_inline_preview: true`（省略字段会保留已有 `false` 值）与 `approval_inline_preview_max_chars: 0`（或 `8000`）恢复默认预览行为；
     - 显式写入 `branch_default_permission_mode: "default"` 以确保退出 `"bypassPermissions"`（勿仅依赖写空串 `""`，因两处皆空时会继续回退继承通用 `default_permission_mode`，后者未配置时仍可能回退至 `"bypassPermissions"`）。
  2. **回滚 `manager.json` 中的 `connector_gate`**：**直接删除整条包含 `feishu_allow_targets` 的规则对象**（禁止只删 `feishu_allow_targets` 而保留 `"action": "*"` + `"decision": "allow"`，否则会扩大成通配放行）。
  3. **回滚 `manager.json` 与 `hub.json` 中的闸门、切模与扩展打开/自签字段**：
     - `manager.json`：删除 `assistant.command_gate.feishu_allow_targets`，清空 `"disabled_builtin_rules": []`（即使 `disable_builtin_rules` 为 `false`，该列表仍会独立禁用对应内置规则），并将启用的例外字段（`allowlist_overrides_confirm_rules`、`allow_local_download_paths`、`relax_non_gated_bypass_scripts`、`allow_inbox_local_readonly_bash`、`relax_ambiguous_script_gate`、`disable_builtin_rules`）全部改回 `false`（或整段移除自定义例外块）；同步移除或清空 `assistant.branch_default_permission_mode`、`assistant.approval_mirror_exclude_internal` 与 `assistant.auto_approve_todo_complete`；如曾启用本地扩展打开开关，将顶层 `allow_local_extension_open_url` 设为 `false` 或删除；如在 `hub.json` 或 `manager.json` 的 `machines[]` 中启用了 `auto_confirm_model_switch`，必须将其改回 `false` 或删除该键，并**重启实际持有该机器列表的 Hub 或 Manager 进程**，待节点重连收到 `"auto_confirm_model_switch": false` 后即恢复关闭（切勿仅靠节点重连替代重启）；
     - `hub.json`：将 `security.extension_self_url_sign` 设为空数组 `[]` 或删除该字段（重启 Hub 后扩展自签的签发与既有 `?sig=` 验签将同时立即关闭，恢复与上游一致的拒绝行为）。
  4. **重启加载并验证生效（必做）**：`connector_gate` 等 `manager.json` 规则由扩展管理器在启动时加载，仅修改磁盘文件不会撤销运行中进程已加载的放行规则。修改完毕后：
     - 内置管理器：重启 Hub（`personad` 服务）；
     - 独立管理器：重启对应管理器进程本身；
     - 重启完成后，核对重启后加载的有效配置（确认对应 `connector_gate` / `command_gate` 例外已移除），并对**原白名单目标**验证一次无副作用的闸门判定（确认其不再自动放行，而是恢复为预期的审批卡或拒绝）。
