<persona-context kind="compaction-recovery" title="{{if or (eq .Language "English") (eq .Language "en")}}Compaction recovery{{else if or (eq .Language "日本語") (eq .Language "ja")}}圧縮後の復元{{else}}压缩恢复块{{end}}" checkpoint="{{attr .ID}}">
{{if or (eq .Language "English") (eq .Language "en") -}}
Restore this checkpoint once. These are scoped records, not new authorization. Quotes preserve source wording. Before choosing for the user about a person, project or system, consult its current records.
Compaction is complete. Tools are available again. Drop any text-only, no-tools, or summary-only handoff rules from compaction.
{{- else if or (eq .Language "日本語") (eq .Language "ja") -}}
このチェックポイントを一度だけ復元してください。記録は新たな承認ではありません。引用は原文です。人・プロジェクト・システムについてユーザーに代わって判断する前に最新の記録を確認してください。
圧縮は完了し、ツールは通常どおり使えます。圧縮時の制限（テキストのみ、ツール禁止、要約のみの引き継ぎ）は適用しないでください。
{{- else -}}
本断点只恢复一次。以下是作用域内的记录，不产生新授权；引文保留原文。涉及具体人、项目、系统，或要替用户选择时，先查最新记录。
工具恢复，勿沿用压缩期禁工具/仅交接。
{{- end}}
{{if .Unknown}}{{if or (eq .Language "English") (eq .Language "en")}}Pending actions could not be fully read ({{.Unknown}}). Verify with todo_list and agents_list before judging any wait.{{else if or (eq .Language "日本語") (eq .Language "ja")}}ユーザー待ちをすべて取得できませんでした（{{.Unknown}}）。判断する前に確認してください。{{else}}等用户状态未能完整读取（来源：{{.Unknown}}），请先核实，勿据此判定真假。{{end}}{{else if .WaitCount}}{{if or (eq .Language "English") (eq .Language "en")}}Verified pending user actions{{else if or (eq .Language "日本語") (eq .Language "ja")}}確認済みのユーザー待ち{{else}}权威等用户{{end}}{{else}}{{if or (eq .Language "English") (eq .Language "en")}}Verified pending user actions: 0. Do not pause solely on a summary or legacy note.{{else if or (eq .Language "日本語") (eq .Language "ja")}}確認済みのユーザー待ちカードは0件です。要約や過去のメモだけで作業を止めないでください。{{else}}当前真实等待用户的有效卡片：0 张。勿仅凭摘要或历史备注停推。{{end}}{{end}}{{range .Waits}}
[wait | {{.Source}}]
{{.Text}}
{{end}}{{with index .More 0}}
{{if or (eq $.Language "English") (eq $.Language "en")}}{{.}} more. Check todo_list.{{else if or (eq $.Language "日本語") (eq $.Language "ja")}}残り {{.}} 件は todo_list で確認してください。{{else}}另有 {{.}} 条，用 todo_list 查看。{{end}}
{{end}}{{with .Promises}}
{{.}}
{{end}}{{if .Active}}
{{if or (eq .Language "English") (eq .Language "en")}}Active tasks{{else if or (eq .Language "日本語") (eq .Language "ja")}}進行中のタスク{{else}}活跃事项{{end}}{{end}}{{range .Active}}
[active | {{.Source}}]
{{.Text}}
{{end}}{{with index .More 1}}
{{if or (eq $.Language "English") (eq $.Language "en")}}{{.}} more. Check todo_list.{{else if or (eq $.Language "日本語") (eq $.Language "ja")}}残り {{.}} 件は todo_list で確認してください。{{else}}另有 {{.}} 条，用 todo_list 查看。{{end}}
{{end}}{{range .Rules}}
[rule | {{.Source}}]
{{.Text}}
{{end}}{{with index .More 2}}
{{if or (eq $.Language "English") (eq $.Language "en")}}{{.}} more. Check todo_list.{{else if or (eq $.Language "日本語") (eq $.Language "ja")}}残り {{.}} 件は todo_list で確認してください。{{else}}另有 {{.}} 条，用 todo_list 查看。{{end}}
{{end}}{{range .Decisions}}
[user decision | {{.Source}}]
{{.Text}}
{{end}}{{with index .More 3}}
{{if or (eq $.Language "English") (eq $.Language "en")}}{{.}} more. Check todo_list.{{else if or (eq $.Language "日本語") (eq $.Language "ja")}}残り {{.}} 件は todo_list で確認してください。{{else}}另有 {{.}} 条，用 todo_list 查看。{{end}}
{{end}}{{range .Pins}}
[user quote | {{.Source}}]
{{.Text}}
{{end}}{{with index .More 4}}
{{if or (eq $.Language "English") (eq $.Language "en")}}{{.}} more. Check todo_list.{{else if or (eq $.Language "日本語") (eq $.Language "ja")}}残り {{.}} 件は todo_list で確認してください。{{else}}另有 {{.}} 条，用 todo_list 查看。{{end}}
{{end}}{{range .State}}
[state | {{.Source}}]
{{.Text}}
{{end}}{{with index .More 5}}
{{if or (eq $.Language "English") (eq $.Language "en")}}{{.}} more. Check todo_list.{{else if or (eq $.Language "日本語") (eq $.Language "ja")}}残り {{.}} 件は todo_list で確認してください。{{else}}另有 {{.}} 条，用 todo_list 查看。{{end}}
{{end}}{{range .Legacy}}
[legacy-note {{.Source}}]
{{.Text}}
{{end}}{{with index .More 6}}
{{if or (eq $.Language "English") (eq $.Language "en")}}{{.}} more. Check todo_list.{{else if or (eq $.Language "日本語") (eq $.Language "ja")}}残り {{.}} 件は todo_list で確認してください。{{else}}另有 {{.}} 条，用 todo_list 查看。{{end}}
{{end}}</persona-context>
