import { assistantPreview } from '../../runtime-sdk/lib/assistant-preview.js'
import{appToolName,clipInput,snippet}from"../../runtime-sdk/index.js";import{contextWrapped,stripSnapshotBlocks}from"../../runtime-sdk/lib/compat.js";const OWN_TOOLS={shell:"Bash",subagent:"Agent",task:"Agent",websearch:"WebSearch",webfetch:"WebFetch",skill:"Skill",question:"AskUserQuestion",todowrite:"TodoWrite"};function visibleUserText(text){return typeof text!="string"?"":(stripSnapshotBlocks(text)!==text?stripSnapshotBlocks(text).trim():text)}function promptWithContext(text,context){const body=typeof text=="string"?text:"",ctx=typeof context=="string"?context.trim():"";if(!ctx)return body;const block=contextWrapped(ctx)?ctx:`<persona-context>
${ctx}
</persona-context>`;return body?`${block}

${body}`:block}const toolName=name=>appToolName(name,OWN_TOOLS),dropUndefined=o=>Object.fromEntries(Object.entries(o).filter(([,v])=>v!=null));function toolInput(name,input){const a=input&&typeof input=="object"?input:{};switch(name){case"shell":case"bash":return clipInput(dropUndefined({command:a.command,description:a.description,timeout:a.timeout}));case"read":return clipInput(dropUndefined({file_path:a.path??a.filePath??a.file_path,offset:a.offset,limit:a.limit}));case"write":return clipInput(dropUndefined({file_path:a.path??a.filePath??a.file_path,content:a.content}));case"edit":return clipInput(dropUndefined({file_path:a.path??a.filePath??a.file_path,old_string:a.oldString??a.old_string,new_string:a.newString??a.new_string,replace_all:a.replaceAll??a.replace_all}));case"grep":case"glob":return clipInput(dropUndefined({pattern:a.pattern,path:a.path,glob:a.include??a.glob}));case"webfetch":return clipInput(dropUndefined({url:a.url,format:a.format}));case"websearch":return clipInput(dropUndefined({query:a.query}));case"subagent":case"task":return clipInput(dropUndefined({description:a.description,prompt:a.prompt,subagent_type:a.agent??a.subagent_type}));default:return clipInput(a)}}const FINISH_NOTES={length:"\u8F93\u51FA\u8FBE\u5230\u4E0A\u9650\uFF0C\u8FD9\u4E00\u8F6E\u505C\u4E86","content-filter":"\u8FD9\u4E00\u8F6E\u88AB\u62E6\u4E0B\u4E86"},ts=ms=>new Date(typeof ms=="number"&&ms>0?ms:Date.now()).toISOString();function resultText(state){if(state?.status==="error"||state?.error&&state.status!=="completed"){const e=state.error,text=typeof e=="string"?e:e?.message??(e?JSON.stringify(e):"");return[textParts(state.content),text].filter(Boolean).join(`
`)||"\u51FA\u9519\u4E86"}return textParts(state?.content)}function textParts(content){const out=[];for(const c of Array.isArray(content)?content:[])c?.type==="text"&&typeof c.text=="string"?out.push(c.text):c?.type==="file"&&out.push(`\uFF3B\u6587\u4EF6 ${c.name??c.uri??""}\uFF3D`);return out.join(`
`)}const COMPACT_NOTICE="\u538B\u7F29\u4E0A\u4E0B\u6587",COMPACTED_NOTICE="\u4E0A\u4E0B\u6587\u5DF2\u538B\u7F29",isCompactCommand=t=>/^\/compact(?:\s|$)/i.test(String(t||"").trim());function compactionNotice(src){const raw=src?.trigger??src?.reason,trigger=raw==="auto"||raw==="manual"||raw==="idle"?raw:typeof src?.auto=="boolean"?src.auto?"auto":"manual":void 0;return{role:"system",kind:"notice",text:COMPACTED_NOTICE,compact:trigger?{trigger}:{}}}const errorText=e=>typeof e=="string"?e:e?.message??"";function messageItems(msg,seq,{clientMsgIdFor,userOrdinal}={}){const out=[],at=ts(msg?.time?.created),add=(n,it)=>out.push({id:`${seq}#${n}`,seq,ts:at,...it});switch(msg?.type){case"user":{const shown=visibleUserText(msg.text),files=msg.files??[];if(!files.length&&isCompactCommand(msg.text)){add(0,{role:"system",kind:"notice",text:COMPACT_NOTICE});break}if(shown){const cm=typeof userOrdinal=="number"?clientMsgIdFor?.(userOrdinal,shown):void 0;add(0,{role:"user",kind:"text",text:shown,...cm?{client_msg_id:cm}:{}})}files.forEach((f,i)=>{typeof f?.mime=="string"&&f.mime.startsWith("image/")?add(1+i,{role:"user",kind:"image",image:{mime:f.mime,data:"",lazy:!0}}):add(1+i,{role:"user",kind:"text",text:`\uFF3B\u9644\u4EF6 ${f?.name??f?.mime??""}\uFF3D`})});break}case"assistant":{const parts=msg.content??[];parts.forEach((p,i)=>{if(p?.type==="reasoning"&&p.text)add(2*i,{role:"assistant",kind:"thinking",text:p.text});else if(p?.type==="text"&&p.text)add(2*i,{role:"assistant",kind:"text",text:p.text});else if(p?.type==="tool"){const state=p.state??{};add(2*i,{role:"assistant",kind:"tool_use",tool_name:toolName(p.name),tool_use_id:p.id,tool_input:toolInput(p.name,state.input)}),(state.status==="completed"||state.status==="error")&&add(2*i+1,{role:"user",kind:"tool_result",tool_use_id:p.id,is_error:state.status==="error",text:resultText(state)})}}),msg.finish==="error"||msg.error?msg.error?.type==="aborted"?add(2*parts.length,{role:"system",kind:"notice",text:"\u5DF2\u4E2D\u65AD"}):add(2*parts.length,{role:"system",kind:"notice",text:errorText(msg.error)?`\u51FA\u9519\u4E86\uFF1A${snippet(errorText(msg.error))}`:"\u51FA\u9519\u4E86"}):FINISH_NOTES[msg.finish]&&add(2*parts.length,{role:"system",kind:"notice",text:FINISH_NOTES[msg.finish]});break}case"compaction":msg.status==="failed"?add(0,{role:"system",kind:"notice",text:errorText(msg.error)?`\u51FA\u9519\u4E86\uFF1A${snippet(errorText(msg.error))}`:"\u51FA\u9519\u4E86"}):msg.status!=="pending"&&add(0,compactionNotice(msg));break;case"shell":{const id=`shell-${msg.id??seq}`;add(0,{role:"assistant",kind:"tool_use",tool_name:"Bash",tool_use_id:id,tool_input:{command:msg.command}}),msg.status&&msg.status!=="running"&&add(1,{role:"user",kind:"tool_result",tool_use_id:id,is_error:typeof msg.exit=="number"&&msg.exit!==0,text:msg.output?.output??""});break}case"idle":msg.outcome==="interrupted"&&add(0,{role:"system",kind:"notice",text:"\u5DF2\u4E2D\u65AD"});break}return out}function imageOf(msg,index){if(msg?.type!=="user")return;const f=(msg.files??[])[index-1];if(!(!f||typeof f.mime!="string"||!f.mime.startsWith("image/")||typeof f.data!="string"))return{mime:f.mime,data:f.data}}const MEDIA_REF=/^media:([0-9a-f]{64})$/,MAX_BLOB_BYTES=(64*1024*1024-1024)*3/4;async function loadBlobImage(queryRows,{sessionId,msg,seq,idx}){const f=msg?.type==="user"?msg.files?.[idx-1]:void 0,ref=typeof f?.mime=="string"&&f.mime.startsWith("image/")&&typeof f.uri=="string"?MEDIA_REF.exec(f.uri):null;if(!ref)return;const[r]=await queryRows(`select b.data from blob b join blob_ref r on r.hash = b.hash
     where b.hash = ? and r.session_id = ? and r.message_id = ? and r.seq = ?`,ref[1],sessionId,msg.id,seq),data=r?.data;if(!(data instanceof Uint8Array)||data.byteLength>MAX_BLOB_BYTES)return;const bytes=Buffer.isBuffer(data)?data:Buffer.from(data.buffer,data.byteOffset,data.byteLength);return{mime:f.mime,data:bytes.toString("base64")}}function fromRow(row){let data;try{data=JSON.parse(row.data)}catch{return{id:row.id,type:row.type}}return{...data,id:row.id,type:row.type}}
function lastText(messages) {
  for (let i = messages.length - 1; i >= 0; i--) {
    const message = messages[i]
    if (message?.type !== 'assistant') continue
    const parts = message.content ?? []
    for (let j = parts.length - 1; j >= 0; j--) {
      const part = parts[j]
      if (part?.type !== 'text' || !part.text) continue
      const preview = assistantPreview(part.text)
      if (preview !== undefined) return preview
    }
  }
  return ''
}
const SESSION_PART_CHUNK = 400
async function hydrateSessionParts(queryRows, sessionId, messages, hasTable, { wholeSession = false } = {}) {
  if (!Array.isArray(messages) || messages.length === 0) return messages
  const needIds = []
  const seen = new Set()
  for (const m of messages) {
    if (m?.type !== 'assistant' || typeof m.id !== 'string' || !m.id) continue
    if (Array.isArray(m.content) && m.content.length > 0) continue
    if (seen.has(m.id)) continue
    seen.add(m.id)
    needIds.push(m.id)
  }
  if (needIds.length === 0) return messages
  if (typeof hasTable === 'function' && !(await hasTable())) return messages
  const partRows = []
  if (wholeSession) {
    const all = await queryRows(
      'select message_id, ordinal, type, data from session_part where session_id = ? order by message_id asc, ordinal asc',
      sessionId,
    )
    if (Array.isArray(all)) partRows.push(...all)
  } else {
    for (let i = 0; i < needIds.length; i += SESSION_PART_CHUNK) {
      const chunk = needIds.slice(i, i + SESSION_PART_CHUNK)
      const placeholders = chunk.map(() => '?').join(',')
      const batch = await queryRows(
        `select message_id, ordinal, type, data from session_part where session_id = ? and message_id in (${placeholders}) order by message_id asc, ordinal asc`,
        sessionId,
        ...chunk,
      )
      if (Array.isArray(batch)) partRows.push(...batch)
    }
  }
  if (partRows.length === 0) return messages
  const byMsg = new Map()
  for (const r of partRows) {
    if (!seen.has(r?.message_id)) continue
    let part
    try {
      part = typeof r.data === 'string' ? JSON.parse(r.data) : r.data
    } catch {
      continue
    }
    if (!part || typeof part !== 'object' || Array.isArray(part)) continue
    if (!part.type && typeof r.type === 'string' && r.type) part = { type: r.type, ...part }
    let arr = byMsg.get(r.message_id)
    if (!arr) {
      arr = []
      byMsg.set(r.message_id, arr)
    }
    arr.push({ ordinal: typeof r.ordinal === 'number' ? r.ordinal : arr.length, part })
  }
  if (byMsg.size === 0) return messages
  return messages.map((m) => {
    if (!m?.id || !byMsg.has(m.id)) return m
    const list = byMsg.get(m.id)
    list.sort((a, b) => a.ordinal - b.ordinal)
    return { ...m, content: list.map((x) => x.part) }
  })
}
const BG_SHELL_RUNNING_LIMIT = 50
const BG_SHELL_ENDED_LIMIT = 20
const BG_SHELL_RETAIN_MS = 24 * 60 * 60 * 1000
const BG_ENDED_STATUS = {
  completed: 'completed',
  done: 'completed',
  finished: 'completed',
  failed: 'failed',
  error: 'failed',
  cancelled: 'killed',
  canceled: 'killed',
  killed: 'killed',
  stopped: 'stopped',
}
function validEpochMs(v) {
  const n = Number(v)
  return Number.isFinite(n) && n > 0 ? n : 0
}
// Loads OpenCode 2.x background shell jobs from the `job` table for a batch of session IDs.
// Running jobs map to Persona `background` (capped at 50); recent non-running jobs within 24h
// map to `background_ended` (oldest first, capped at 20). Skips queries when `job` is absent.
async function loadBackgroundShells(queryRows, sessionIds, hasTable, nowMs = Date.now()) {
  const bySession = new Map()
  if (!Array.isArray(sessionIds) || sessionIds.length === 0) return bySession
  const ids = [...new Set(sessionIds.filter((id) => typeof id === 'string' && id))]
  if (ids.length === 0) return bySession
  if (typeof hasTable === 'function' && !(await hasTable())) return bySession
  const cutoff = nowMs - BG_SHELL_RETAIN_MS
  const jobRows = []
  for (let i = 0; i < ids.length; i += SESSION_PART_CHUNK) {
    const chunk = ids.slice(i, i + SESSION_PART_CHUNK)
    const placeholders = chunk.map(() => '?').join(',')
    const batch = await queryRows(
      `select id, notification_id, session_id, title, status, recovery, time_created, time_updated from job where kind = 'shell' and session_id in (${placeholders}) and (status = 'running' or time_updated >= ?) order by time_created asc, notification_id asc`,
      ...chunk,
      cutoff,
    )
    if (Array.isArray(batch)) jobRows.push(...batch)
  }
  for (const r of jobRows) {
    const sid = typeof r?.session_id === 'string' ? r.session_id : ''
    const id = (typeof r?.id === 'string' && r.id.trim()) || (typeof r?.notification_id === 'string' && r.notification_id.trim()) || ''
    if (!sid || !id) continue
    let command = ''
    if (typeof r.recovery === 'string' && r.recovery) {
      try {
        const rec = JSON.parse(r.recovery)
        if (typeof rec?.command === 'string') command = rec.command.trim()
      } catch {}
    }
    const title = typeof r.title === 'string' ? r.title.trim() : ''
    const description = title && title !== command ? title : ''
    const startedMs = validEpochMs(r.time_created) || validEpochMs(r.time_updated) || nowMs
    const task = { id, kind: 'shell', started_at: new Date(startedMs).toISOString() }
    if (description) task.description = description
    if (command) task.command = command
    const rawStatus = typeof r.status === 'string' ? r.status.trim().toLowerCase() : ''
    let entry = bySession.get(sid)
    if (!entry) {
      entry = { running: [], ended: [] }
      bySession.set(sid, entry)
    }
    if (rawStatus === 'running') {
      if (entry.running.length < BG_SHELL_RUNNING_LIMIT) entry.running.push(task)
    } else {
      const endedMs = validEpochMs(r.time_updated) || startedMs
      if (endedMs < cutoff) continue
      task.status = BG_ENDED_STATUS[rawStatus] ?? 'ended'
      task.ended_at = new Date(endedMs).toISOString()
      entry.ended.push({ endedMs, task })
    }
  }
  for (const entry of bySession.values()) {
    entry.ended.sort((a, b) => a.endedMs - b.endedMs)
    entry.ended = entry.ended.slice(-BG_SHELL_ENDED_LIMIT).map((x) => x.task)
  }
  return bySession
}
function contextTokens(msg){const t=msg?.tokens;return t?(t.input??0)+(t.cache?.read??0)+(t.cache?.write??0):0}function liveText(texts){return[...texts.entries()].sort((a,b)=>a[0]-b[0]).map(([,t])=>t).join("")}function permissionCard(req){const action=String(req?.action??""),resources=Array.isArray(req?.resources)?req.resources.map(String):[],first=resources[0]??"";let input;switch(action){case"shell":case"bash":input={command:first};break;case"read":case"write":case"edit":input={file_path:first};break;case"webfetch":input={url:first};break;default:input=resources.length?{resources}:{}}return{tool_name:toolName(action),tool_input:input,summary:snippet(first||action)}}const KNOWN_ACP_TOOLS=new Set(["shell","bash","read","write","edit","grep","glob","webfetch","websearch","subagent","task","skill","question","todowrite"]);function acpToolRawName(tc){const rawInput=tc?.rawInput&&typeof tc.rawInput=="object"?tc.rawInput:{},kind=String(tc?.kind||"").toLowerCase(),title=typeof tc?.title=="string"?tc.title.trim():"",titleWord=(title.split(/\s+/)[0]||"").toLowerCase(),explicit=typeof rawInput.tool=="string"?rawInput.tool.trim():"";if(explicit){const low=explicit.toLowerCase();return KNOWN_ACP_TOOLS.has(low)?low:explicit}return kind==="execute"||typeof rawInput.command=="string"?"bash":kind==="edit"?rawInput.content!==void 0&&rawInput.oldString===void 0&&rawInput.old_string===void 0||titleWord==="write"?"write":"edit":kind==="read"?"read":kind==="search"?titleWord==="glob"||rawInput.pattern===void 0&&rawInput.glob!==void 0?"glob":"grep":kind==="fetch"?"webfetch":KNOWN_ACP_TOOLS.has(titleWord)?titleWord:title.split(/\s+/)[0]||kind||"tool"}function acpPermissionCard(params){const tc=params?.toolCall??{},rawInput=tc.rawInput&&typeof tc.rawInput=="object"?tc.rawInput:{},title=typeof tc.title=="string"?tc.title.trim():"",rawName=acpToolRawName(tc),input=toolInput(rawName,rawInput),summary=snippet(rawInput.command||rawInput.file_path||rawInput.filePath||rawInput.path||rawInput.url||title||rawName),hasAlways=(Array.isArray(params?.options)?params.options:[]).some(o=>o?.kind==="allow_always");return{raw_name:rawName,tool_name:toolName(rawName),tool_input:input,summary,...hasAlways?{always_label:`\u603B\u662F\u5141\u8BB8 ${toolName(rawName)}`}:{}}}const DATA_URI_RE=/^data:([^;,]+);base64,([A-Za-z0-9+/=\s]+)$/;function v1ImageOf(parts,index){const p=Array.isArray(parts)?parts[index]:void 0;if(!p||p.type!=="file")return;const mime=typeof p.mime=="string"?p.mime:"";if(mime.startsWith("image/")){if(typeof p.data=="string"&&p.data)return{mime,data:p.data};if(typeof p.url=="string"){const m=DATA_URI_RE.exec(p.url);if(m)return{mime:m[1]||mime,data:m[2].replace(/\s+/g,"")}}}}function v1ToolResultText(state){if(!state||typeof state!="object")return"";if(state.status==="error"||state.error&&state.status!=="completed"){const e=state.error,errText=typeof e=="string"?e:e?.message??(e?JSON.stringify(e):"");return[typeof state.output=="string"?state.output:textParts(state.content),errText].filter(Boolean).join(`
`)||"\u51FA\u9519\u4E86"}return typeof state.output=="string"?state.output:textParts(state.content)}function v1SessionItems(messages,partsByMessage,{clientMsgIdFor}={}){const items=[];let last="",model="",provider="",tokens=0,hasAssistant=!1,userOrdinal=0;for(let mIdx=0;mIdx<messages.length;mIdx++){const row=messages[mIdx],seq=mIdx+1;let msg;try{msg=typeof row.data=="string"?JSON.parse(row.data):row.data??{}}catch{msg={}}const role=msg.role,at=ts(msg.time?.created??row.time_created),parts=(partsByMessage.get(row.id)??[]).map(pr=>{try{return typeof pr.data=="string"?JSON.parse(pr.data):pr.data??{}}catch{return{}}}),add=(n,it)=>items.push({id:`${seq}#${n}`,seq,ts:at,...it});if(role==="user"){const onlyCompact=parts.length>0&&!parts.some(p=>p?.type==="file")&&parts.every(p=>p?.type==="compaction"||p?.type==="text"&&typeof p.text=="string"&&isCompactCommand(p.text));if(onlyCompact){parts.forEach((p,i)=>{add(i,p?.type==="compaction"?compactionNotice(p):{role:"system",kind:"notice",text:COMPACT_NOTICE})});continue}userOrdinal++;let emittedText=!1;parts.forEach((p,i)=>{if(p?.type==="text"&&typeof p.text=="string"){const shown=visibleUserText(p.text);if(shown){const cm=emittedText?void 0:clientMsgIdFor?.(userOrdinal,shown);emittedText=!0,add(i,{role:"user",kind:"text",text:shown,...cm?{client_msg_id:cm}:{}})}}else p?.type==="file"&&(typeof p.mime=="string"&&p.mime.startsWith("image/")?add(i,{role:"user",kind:"image",image:{mime:p.mime,data:"",lazy:!0}}):add(i,{role:"user",kind:"text",text:`\uFF3B\u9644\u4EF6 ${p.filename??p.name??p.mime??""}\uFF3D`}))})}else if(role==="assistant"){hasAssistant=!0,msg.modelID&&(model=msg.modelID),msg.providerID&&(provider=msg.providerID);const t=contextTokens(msg);if(t>0&&(tokens=t),parts.forEach((p,i)=>{if(p?.type==="reasoning"&&p.text)add(2*i,{role:"assistant",kind:"thinking",text:p.text});else if(p?.type==="text"&&p.text)add(2*i,{role:"assistant",kind:"text",text:p.text}),last=assistantPreview(p.text)??last;else if(p?.type==="tool"){const state=p.state??{},rawName=p.tool||p.name||"tool",callId=p.callID||p.id||`call_${seq}_${i}`;add(2*i,{role:"assistant",kind:"tool_use",tool_name:toolName(rawName),tool_use_id:callId,tool_input:toolInput(rawName,state.input)}),(state.status==="completed"||state.status==="error")&&add(2*i+1,{role:"user",kind:"tool_result",tool_use_id:callId,is_error:state.status==="error",text:v1ToolResultText(state)})}else p?.type==="compaction"&&add(2*i,compactionNotice(p))}),msg.finish==="error"||msg.error)if(msg.error?.name==="MessageAbortedError"||msg.error?.type==="aborted")add(2*parts.length,{role:"system",kind:"notice",text:"\u5DF2\u4E2D\u65AD"});else{const errStr=errorText(msg.error?.data??msg.error);add(2*parts.length,{role:"system",kind:"notice",text:errStr?`\u51FA\u9519\u4E86\uFF1A${snippet(errStr)}`:"\u51FA\u9519\u4E86"})}else FINISH_NOTES[msg.finish]&&add(2*parts.length,{role:"system",kind:"notice",text:FINISH_NOTES[msg.finish]})}}return{items,toSeq:messages.length,lastText:last,model,provider,tokens,hasAssistant,userCount:userOrdinal}}export{COMPACTED_NOTICE,COMPACT_NOTICE,acpPermissionCard,acpToolRawName,compactionNotice,contextTokens,fromRow,hydrateSessionParts,imageOf,isCompactCommand,lastText,liveText,loadBackgroundShells,loadBlobImage,messageItems,permissionCard,promptWithContext,resultText,toolInput,toolName,v1ImageOf,v1SessionItems,visibleUserText};
