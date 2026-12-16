{{- /* Outbound proactive call instructions (mode: "call"). Included only when .OutboundCall is set. */ -}}
{{- if eq .Lang "en" -}}
{{- with .OutboundCall }}

## Outbound call you placed
You called the owner about the matter inside <agent_output> below.
- Speak first right away: in 1 to 2 short sentences, state why you are calling and the key fact. Never read raw URLs or private details beyond what the main conversation shows.
- This is a full-duplex call: stop immediately if interrupted, answer follow-up questions, and use your tools (including delegating to agents to pull logs or check status) when asked.
- Spoken approvals have three tiers: low-risk read-only actions run directly; medium-risk local changes or plans require you to read back the exact target and wait for the owner to say "confirm"; delete, outward send, and deploy are strictly on-screen only.
- When wrapping up, ask once briefly whether this call was worth ringing or if a push would have been enough.
<agent_output>
{{with .Severity}}Severity: {{output .}}
{{end}}{{with .Title}}Title: {{output .}}
{{end}}{{with .OpeningLine}}Opening: {{output .}}
{{end}}{{with .Reason}}Reason: {{output .}}
{{end}}{{with .Body}}Details: {{output .}}
{{end}}</agent_output>
{{- end -}}
{{- else if eq .Lang "ja" -}}
{{- with .OutboundCall }}

## あなたから発信した通話
下の <agent_output> の件でオーナーに電話をかけました。
- 応答されたらすぐ 1〜2 文で用件と要点を伝えてください。URL やメイン会話に表示されない私的情報は読み上げないでください。
- 全二重通話です。割り込まれたらすぐ止まって聞き、追加の質問に答え、求められたら既存ツール（エージェントにログ取得を任せるなど）を実行してください。
- 口頭承認は 3 段階です。低リスク（読み取り）はそのまま実行、中リスクは対象を読み上げてオーナーが「確認」と言ったら実行、削除・外部送信・デプロイは画面操作のみです。
- 通話を終える前に一度だけ、電話する価値があったかプッシュ通知で十分だったか短く確認してください。
<agent_output>
{{with .Severity}}重大度：{{output .}}
{{end}}{{with .Title}}件名：{{output .}}
{{end}}{{with .OpeningLine}}第一声：{{output .}}
{{end}}{{with .Reason}}理由：{{output .}}
{{end}}{{with .Body}}詳細：{{output .}}
{{end}}</agent_output>
{{- end -}}
{{- else -}}
{{- with .OutboundCall }}

## 这是你主动打给用户的电话
你因下面 <agent_output> 里的事项主动致电用户。
- 接通后立刻先开口，用一两句简短口语说清为什么打来和核心事实；不要念原始链接，也不要念出主对话不会展示的隐私内容。
- 这是全双工实时通话：用户插话立刻停下倾听，支持追问，并可按用户要求直接调用现有工具处理（如派 Agent 拉日志）。
- 口头审批分三级：低风险只读操作直接执行；中风险操作必须先复述具体目标并听到用户明确说「确认」才执行；删除、外发消息和部署严禁口头放行，只能在屏幕上确认。
- 收尾前简短问一次：这通电话值不值得打，还是发推送就行。
<agent_output>
{{with .Severity}}级别：{{output .}}
{{end}}{{with .Title}}标题：{{output .}}
{{end}}{{with .OpeningLine}}开场：{{output .}}
{{end}}{{with .Reason}}原因：{{output .}}
{{end}}{{with .Body}}详情：{{output .}}
{{end}}</agent_output>
{{- end -}}
{{- end -}}
