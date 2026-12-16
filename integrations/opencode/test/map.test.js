import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  COMPACTED_NOTICE,
  COMPACT_NOTICE,
  acpPermissionCard,
  compactionNotice,
  contextTokens,
  fromRow,
  hydrateSessionParts,
  imageOf,
  isCompactCommand,
  lastText,
  liveText,
  loadBackgroundShells,
  messageItems,
  permissionCard,
  promptWithContext,
  resultText,
  toolInput,
  toolName,
  v1ImageOf,
  v1SessionItems,
  visibleUserText,
} from '../lib/map.js'

const T = 1_790_000_000_000

test('tools get the names and arguments the apps draw', () => {
  assert.deepEqual(['shell', 'read', 'write', 'edit', 'grep', 'glob', 'subagent', 'websearch', 'webfetch', 'skill', 'patch'].map(toolName),
    ['Bash', 'Read', 'Write', 'Edit', 'Grep', 'Glob', 'Agent', 'WebSearch', 'WebFetch', 'Skill', 'patch'])
  assert.deepEqual(toolInput('shell', { command: 'ls', description: 'list', timeout: 5, extra: 1 }), { command: 'ls', description: 'list', timeout: 5 })
  assert.deepEqual(toolInput('read', { path: '/a', offset: 2, limit: 10 }), { file_path: '/a', offset: 2, limit: 10 })
  assert.deepEqual(toolInput('write', { path: '/a', content: 'x' }), { file_path: '/a', content: 'x' })
  assert.deepEqual(toolInput('edit', { path: '/a', oldString: 'o', newString: 'n' }), { file_path: '/a', old_string: 'o', new_string: 'n' })
  assert.deepEqual(toolInput('grep', { pattern: 'x', path: '.' }), { pattern: 'x', path: '.' })
  assert.deepEqual(toolInput('subagent', { description: 'd', prompt: 'p', agent: 'explore', background: false }), { description: 'd', prompt: 'p', subagent_type: 'explore' })
  assert.deepEqual(toolInput('weird', { a: 1 }), { a: 1 })
})

test('a user message gives its text and its attachments', () => {
  const items = messageItems({ type: 'user', time: { created: T }, text: 'look', files: [{ mime: 'image/png', name: 'a.png', data: 'AAAA' }, { mime: 'text/plain', name: 'n.txt', data: 'x' }] }, 7)
  assert.deepEqual(items.map((i) => [i.id, i.role, i.kind, i.text ?? i.image?.mime]), [
    ['7#0', 'user', 'text', 'look'], ['7#1', 'user', 'image', 'image/png'], ['7#2', 'user', 'text', '［附件 n.txt］']])
  assert.deepEqual(items[1].image, { mime: 'image/png', data: '', lazy: true }, 'a placeholder in Item.image: the bytes come from session.image')
  assert.equal(items[0].seq, 7)
  assert.deepEqual(imageOf({ type: 'user', files: [{ mime: 'image/png', data: 'AAAA' }] }, 1), { mime: 'image/png', data: 'AAAA' })
  assert.equal(imageOf({ type: 'user', files: [{ mime: 'image/png', data: 'AAAA' }] }, 2), undefined)
})

test('an assistant message: reasoning, text, tool calls with their results, ids that do not move when a result arrives', () => {
  const part = (extra) => ({ type: 'tool', id: 'call_1', name: 'shell', state: { status: 'pending', input: { command: 'ls' } }, ...extra })
  const running = { type: 'assistant', time: { created: T }, content: [{ type: 'reasoning', text: 'hmm' }, { type: 'text', text: 'Looking.' }, part(), part({ id: 'call_2', name: 'read', state: { status: 'running', input: { path: '/a' } } })] }
  const a = messageItems(running, 9)
  assert.deepEqual(a.map((i) => [i.id, i.kind]), [['9#0', 'thinking'], ['9#2', 'text'], ['9#4', 'tool_use'], ['9#6', 'tool_use']])
  const done = structuredClone(running)
  done.content[2].state = { status: 'completed', input: { command: 'ls' }, content: [{ type: 'text', text: 'a\nb' }] }
  done.content[3].state = { status: 'error', input: { path: '/a' }, error: { message: 'no such file' } }
  const b = messageItems(done, 9)
  assert.deepEqual(b.map((i) => [i.id, i.kind]), [['9#0', 'thinking'], ['9#2', 'text'], ['9#4', 'tool_use'], ['9#5', 'tool_result'], ['9#6', 'tool_use'], ['9#7', 'tool_result']])
  assert.deepEqual(b.filter((i) => i.kind === 'tool_use').map((i) => i.id), a.filter((i) => i.kind === 'tool_use').map((i) => i.id))
  assert.equal(b[3].text, 'a\nb')
  assert.equal(b[3].tool_use_id, 'call_1')
  assert.equal(b[3].is_error, false)
  assert.equal(b[5].is_error, true)
  assert.equal(b[5].text, 'no such file')
  assert.equal(b[2].tool_name, 'Bash')
  assert.deepEqual(b[2].tool_input, { command: 'ls' })
})

test('failures, interruptions, compactions and user shell commands', () => {
  assert.deepEqual(messageItems({ type: 'assistant', content: [], finish: 'error', error: { type: 'provider.auth', message: 'not available' } }, 3).map((i) => i.text), ['出错了：not available'])
  assert.deepEqual(messageItems({ type: 'assistant', content: [{ type: 'text', text: 'partial' }], finish: 'error', error: { type: 'aborted', message: 'Step interrupted' } }, 3).map((i) => i.text), ['partial', '已中断'])
  assert.deepEqual(messageItems({ type: 'assistant', content: [{ type: 'text', text: 'half' }], finish: 'length' }, 3).map((i) => i.text), ['half', '输出达到上限，这一轮停了'])
  assert.deepEqual(messageItems({ type: 'assistant', content: [], finish: 'content-filter' }, 3).map((i) => i.text), ['这一轮被拦下了'])
  assert.deepEqual(messageItems({ type: 'assistant', content: [{ type: 'text', text: 'done' }], finish: 'stop' }, 3).map((i) => i.text), ['done'])
  assert.deepEqual(messageItems({ type: 'idle', outcome: 'interrupted' }, 4).map((i) => i.text), ['已中断'])
  assert.deepEqual(messageItems({ type: 'idle', outcome: 'succeeded' }, 4), [])
  const cmp = messageItems({ type: 'compaction', status: 'completed' }, 5)
  assert.deepEqual(cmp.map((i) => [i.role, i.kind, i.text, i.compact]), [['system', 'notice', COMPACTED_NOTICE, {}]])
  const cmpManual = messageItems({ type: 'compaction', status: 'completed', reason: 'manual' }, 5)
  assert.deepEqual(cmpManual.map((i) => [i.role, i.kind, i.text, i.compact]), [['system', 'notice', COMPACTED_NOTICE, { trigger: 'manual' }]])
  const cmpAuto = messageItems({ type: 'compaction', status: 'completed', reason: 'auto' }, 5)
  assert.deepEqual(cmpAuto.map((i) => [i.role, i.kind, i.text, i.compact]), [['system', 'notice', COMPACTED_NOTICE, { trigger: 'auto' }]])
  assert.deepEqual(messageItems({ type: 'compaction', status: 'pending' }, 5), [])
  const cmpFailed = messageItems({ type: 'compaction', status: 'failed', error: { message: 'template mismatch' } }, 5)
  assert.deepEqual(cmpFailed.map((i) => [i.role, i.kind, i.text, i.compact]), [['system', 'notice', '出错了：template mismatch', undefined]])
  const sh = messageItems({ id: 'msg_x', type: 'shell', command: 'echo hi', status: 'completed', exit: 1, output: { output: 'hi\n' } }, 6)
  assert.deepEqual(sh.map((i) => [i.kind, i.tool_name ?? i.text, i.is_error]), [['tool_use', 'Bash', undefined], ['tool_result', 'hi\n', true]])
  for (const type of ['system', 'synthetic', 'model-switched', 'agent-switched', 'location-switched']) assert.deepEqual(messageItems({ type, text: 'x' }, 1), [])
})

test('rows, list helpers and cards', () => {
  assert.deepEqual(fromRow({ id: 'm1', type: 'user', data: '{"text":"hi","time":{"created":1}}' }), { text: 'hi', time: { created: 1 }, id: 'm1', type: 'user' })
  assert.deepEqual(fromRow({ id: 'm2', type: 'user', data: '{oops' }), { id: 'm2', type: 'user' })
  assert.equal(lastText([{ type: 'assistant', content: [{ type: 'text', text: 'first' }] }, { type: 'user', text: 'q' }, { type: 'assistant', content: [{ type: 'tool', name: 'shell' }, { type: 'text', text: 'last  words' }] }]), 'last words')
  assert.equal(contextTokens({ tokens: { input: 100, output: 50, reasoning: 5, cache: { read: 400, write: 10 } } }), 510)
  assert.equal(contextTokens({}), 0)
  assert.equal(liveText(new Map([[1, 'B'], [0, 'A']])), 'AB')
  assert.equal(resultText({ status: 'error', error: 'boom' }), 'boom')
  assert.deepEqual(permissionCard({ action: 'shell', resources: ['rm -rf build'] }), { tool_name: 'Bash', tool_input: { command: 'rm -rf build' }, summary: 'rm -rf build' })
  assert.deepEqual(permissionCard({ action: 'edit', resources: ['/a/b.js'] }).tool_input, { file_path: '/a/b.js' })
  assert.deepEqual(permissionCard({ action: 'mcp_x', resources: ['a', 'b'] }).tool_input, { resources: ['a', 'b'] })
})

test('context snapshot stripping hides attribute-less persona-context while preserving forwarded blocks', () => {
  const wrapped = promptWithContext('帮我看下今天的日程', '当前时间：2026-11-20')
  assert.match(wrapped, /^<persona-context>\n当前时间：2026-11-20\n<\/persona-context>\n\n帮我看下今天的日程$/)
  assert.equal(visibleUserText(wrapped), '帮我看下今天的日程')
  assert.equal(visibleUserText('<jarvis-context>\nlegacy\n</jarvis-context>\n\nhi'), 'hi')

  const forwarded = '<persona-context kind="forward" author="alice">\nquoted text\n</persona-context>\n\n请总结'
  assert.equal(visibleUserText(forwarded), forwarded)

  const items = messageItems({ type: 'user', time: { created: T }, text: wrapped }, 12)
  assert.equal(items.length, 1)
  assert.equal(items[0].text, '帮我看下今天的日程')
})

test('v1SessionItems, v1ImageOf, and acpPermissionCard map opencode 1.x DB and ACP permissions', () => {
  const messages = [
    { id: 'm1', time_created: T, data: JSON.stringify({ role: 'user', time: { created: T } }) },
    {
      id: 'm2',
      time_created: T + 1,
      data: JSON.stringify({
        role: 'assistant',
        modelID: 'claude-sonnet-4-6',
        providerID: 'opencode-go',
        tokens: { input: 200, cache: { read: 800 } },
        time: { created: T + 1, completed: T + 2 },
      }),
    },
  ]
  const parts = new Map([
    ['m1', [
      { id: 'p1', data: JSON.stringify({ type: 'text', text: promptWithContext('看这张图', 'ctx') }) },
      { id: 'p2', data: JSON.stringify({ type: 'file', mime: 'image/png', filename: 'a.png', url: 'data:image/png;base64,QUFB' }) },
      { id: 'p3', data: JSON.stringify({ type: 'file', mime: 'text/plain', filename: 'note.txt' }) },
    ]],
    ['m2', [
      { id: 'p4', data: JSON.stringify({ type: 'reasoning', text: 'thinking...' }) },
      { id: 'p5', data: JSON.stringify({ type: 'tool', callID: 'call_1', tool: 'bash', state: { status: 'completed', input: { command: 'pwd' }, output: '/tmp\n' } }) },
      { id: 'p6', data: JSON.stringify({ type: 'text', text: 'Done.' }) },
    ]],
  ])
  const res = v1SessionItems(messages, parts, { clientMsgIdFor: (ordinal, txt) => (ordinal === 1 && txt === '看这张图' ? 'cm_1' : undefined) })
  assert.equal(res.toSeq, 2)
  assert.equal(res.model, 'claude-sonnet-4-6')
  assert.equal(res.provider, 'opencode-go')
  assert.equal(res.tokens, 1000)
  assert.equal(res.lastText, 'Done.')
  assert.equal(res.items[0].text, '看这张图')
  assert.equal(res.items[0].client_msg_id, 'cm_1')
  assert.deepEqual(res.items[1].image, { mime: 'image/png', data: '', lazy: true })
  assert.equal(res.items[2].text, '［附件 note.txt］')
  assert.deepEqual(res.items.slice(3).map((i) => i.kind), ['thinking', 'tool_use', 'tool_result', 'text'])
  assert.deepEqual(v1ImageOf(parts.get('m1').map((p) => JSON.parse(p.data)), 1), { mime: 'image/png', data: 'QUFB' })

  const card = acpPermissionCard({
    toolCall: { title: 'bash', kind: 'execute', rawInput: { command: 'rm -rf dist' } },
    options: [{ optionId: 'always', kind: 'allow_always', name: 'Always allow' }],
  })
  assert.equal(card.tool_name, 'Bash')
  assert.equal(card.raw_name, 'bash')
  assert.equal(card.summary, 'rm -rf dist')
  assert.equal(card.always_label, '总是允许 Bash')
})

test('assistant preview filters standalone botmux lines in both database formats', () => {
  const marker = 'BOTMUX_NOTHING_TO_SEND'
  const words = 'The manual calls it ' + marker
  const texts = [words + '\n  ' + marker + '\r\nDetails.', marker]
  const messages = texts.map((text, i) => ({ id: 'm' + i, type: 'assistant', content: [{ type: 'text', text }] }))
  assert.equal(lastText(messages), words + ' Details.')
  const rows = messages.map(({ id }) => ({ id, data: JSON.stringify({ role: 'assistant' }) }))
  const parts = new Map(messages.map(({ id, content }) => [id, content.map(p => ({ data: JSON.stringify(p) }))]))
  const result = v1SessionItems(rows, parts)
  assert.equal(result.lastText, words + ' Details.')
  assert.deepEqual(result.items.map(i => i.text), texts)
})

test('hydrateSessionParts fills empty assistant content from session_part in ordinal order and preserves legacy inline rows', async () => {
  const queries = []
  const queryRows = async (sql, ...params) => {
    queries.push({ sql, params })
    return [
      { message_id: 'm_v24', ordinal: 2, type: 'text', data: JSON.stringify({ text: 'final answer' }) },
      { message_id: 'm_v24', ordinal: 0, type: 'reasoning', data: JSON.stringify({ type: 'reasoning', text: 'plan' }) },
      { message_id: 'm_v24', ordinal: 1, type: 'tool', data: JSON.stringify({ type: 'tool', id: 'call_1', name: 'shell', state: { status: 'completed', input: { command: 'ls' }, content: [{ type: 'text', text: 'ok' }] } }) },
      { message_id: 'm_v24', ordinal: 3, type: 'text', data: '{corrupt' },
      { message_id: 'm_inline', ordinal: 0, type: 'text', data: JSON.stringify({ type: 'text', text: 'must not overwrite' }) },
    ]
  }
  const input = [
    { id: 'u1', type: 'user', text: 'hi' },
    { id: 'm_inline', type: 'assistant', content: [{ type: 'text', text: 'legacy inline' }] },
    { id: 'm_v24', type: 'assistant', content: [] },
    { id: 'm_empty', type: 'assistant', content: [] },
  ]
  const out = await hydrateSessionParts(queryRows, 'ses_1', input, async () => true)
  assert.equal(queries.length, 1)
  assert.deepEqual(queries[0].params, ['ses_1', 'm_v24', 'm_empty'])
  assert.deepEqual(out[1].content, [{ type: 'text', text: 'legacy inline' }])
  assert.deepEqual(out[2].content.map((p) => p.type), ['reasoning', 'tool', 'text'])
  assert.equal(out[2].content[2].text, 'final answer')
  assert.deepEqual(out[3].content, [])

  // Pre-2.4 DBs without session_part skip the part query completely.
  let called = 0
  const skipped = await hydrateSessionParts(async () => { called++; return [] }, 'ses_1', input, async () => false)
  assert.equal(called, 0)
  assert.deepEqual(skipped[2].content, [])

  // Chunks large batches when wholeSession is false and uses a single query when wholeSession is true.
  const many = Array.from({ length: 450 }, (_, i) => ({ id: `m_${i}`, type: 'assistant', content: [] }))
  const chunkCalls = []
  await hydrateSessionParts(async (sql, ...params) => { chunkCalls.push({ sql, params }); return [] }, 'ses_big', many, async () => true)
  assert.equal(chunkCalls.length, 2)
  assert.equal(chunkCalls[0].params.length, 401)
  assert.equal(chunkCalls[1].params.length, 51)

  const wholeCalls = []
  await hydrateSessionParts(async (sql, ...params) => { wholeCalls.push({ sql, params }); return [] }, 'ses_big', many, async () => true, { wholeSession: true })
  assert.equal(wholeCalls.length, 1)
  assert.deepEqual(wholeCalls[0].params, ['ses_big'])
})

test('loadBackgroundShells maps OpenCode 2.x job rows, enforces 24h cutoff and caps, and skips missing tables', async () => {
  const nowMs = Date.parse('2026-12-14T12:00:00.000Z')
  const h = 60 * 60 * 1000
  let skippedCalls = 0
  const absent = await loadBackgroundShells(async () => { skippedCalls++; return [] }, ['ses_1'], async () => false, nowMs)
  assert.equal(skippedCalls, 0)
  assert.equal(absent.size, 0)

  const queries = []
  const rows = [
    {
      id: 'sh_run_titled',
      notification_id: 'msg_1',
      session_id: 'ses_1',
      title: 'Run test suite',
      status: 'running',
      recovery: JSON.stringify({ kind: 'shell', sessionID: 'ses_1', shellID: 'sh_run_titled', command: 'npm test' }),
      time_created: nowMs - 2 * h,
      time_updated: nowMs - 2 * h,
    },
    {
      id: 'sh_run_same_title',
      notification_id: 'msg_2',
      session_id: 'ses_1',
      title: 'make watch',
      status: 'running',
      recovery: JSON.stringify({ kind: 'shell', sessionID: 'ses_1', shellID: 'sh_run_same_title', command: 'make watch' }),
      time_created: nowMs - 30 * h, // >24h old but still running
      time_updated: nowMs - 30 * h,
    },
    {
      id: 'sh_done',
      notification_id: 'msg_3',
      session_id: 'ses_1',
      title: 'Build',
      status: 'completed',
      recovery: JSON.stringify({ kind: 'shell', command: 'npm run build' }),
      time_created: nowMs - 3 * h,
      time_updated: nowMs - 2 * h,
    },
    {
      id: 'sh_err',
      notification_id: 'msg_4',
      session_id: 'ses_1',
      title: 'Lint',
      status: 'error',
      recovery: '{invalid json',
      time_created: nowMs - 4 * h,
      time_updated: nowMs - 1 * h,
    },
    {
      id: 'sh_cancel',
      notification_id: 'msg_5',
      session_id: 'ses_1',
      title: null,
      status: 'cancelled',
      recovery: JSON.stringify({ kind: 'shell', command: 'sleep 300' }),
      time_created: nowMs - 5 * h,
      time_updated: nowMs - 30 * 60 * 1000,
    },
    {
      id: 'sh_stale',
      notification_id: 'msg_6',
      session_id: 'ses_1',
      title: 'Old job',
      status: 'completed',
      recovery: JSON.stringify({ kind: 'shell', command: 'echo old' }),
      time_created: nowMs - 30 * h,
      time_updated: nowMs - 25 * h,
    },
  ]
  const map = await loadBackgroundShells(
    async (sql, ...params) => { queries.push({ sql, params }); return rows },
    ['ses_1', 'ses_1'],
    async () => true,
    nowMs,
  )
  assert.equal(queries.length, 1)
  assert.deepEqual(queries[0].params, ['ses_1', nowMs - 24 * h])

  const entry = map.get('ses_1')
  assert.deepEqual(entry.running, [
    {
      id: 'sh_run_titled',
      kind: 'shell',
      description: 'Run test suite',
      command: 'npm test',
      started_at: new Date(nowMs - 2 * h).toISOString(),
    },
    {
      id: 'sh_run_same_title',
      kind: 'shell',
      command: 'make watch',
      started_at: new Date(nowMs - 30 * h).toISOString(),
    },
  ])
  assert.deepEqual(entry.ended, [
    {
      id: 'sh_done',
      kind: 'shell',
      description: 'Build',
      command: 'npm run build',
      started_at: new Date(nowMs - 3 * h).toISOString(),
      status: 'completed',
      ended_at: new Date(nowMs - 2 * h).toISOString(),
    },
    {
      id: 'sh_err',
      kind: 'shell',
      description: 'Lint',
      started_at: new Date(nowMs - 4 * h).toISOString(),
      status: 'failed',
      ended_at: new Date(nowMs - 1 * h).toISOString(),
    },
    {
      id: 'sh_cancel',
      kind: 'shell',
      command: 'sleep 300',
      started_at: new Date(nowMs - 5 * h).toISOString(),
      status: 'killed',
      ended_at: new Date(nowMs - 30 * 60 * 1000).toISOString(),
    },
  ])

  // Caps running at 50 and ended at the newest 20 (oldest first).
  const manyRows = []
  for (let i = 0; i < 60; i++) {
    manyRows.push({
      id: `sh_r_${i}`,
      notification_id: `n_r_${i}`,
      session_id: 'ses_cap',
      title: `run ${i}`,
      status: 'running',
      recovery: JSON.stringify({ kind: 'shell', command: `cmd ${i}` }),
      time_created: nowMs - (60 - i) * 1000,
      time_updated: nowMs - (60 - i) * 1000,
    })
  }
  for (let i = 0; i < 25; i++) {
    manyRows.push({
      id: `sh_e_${i}`,
      notification_id: `n_e_${i}`,
      session_id: 'ses_cap',
      title: `end ${i}`,
      status: 'done',
      recovery: JSON.stringify({ kind: 'shell', command: `done ${i}` }),
      time_created: nowMs - (100 - i) * 1000,
      time_updated: nowMs - (25 - i) * 1000,
    })
  }
  const capped = await loadBackgroundShells(async () => manyRows, ['ses_cap'], async () => true, nowMs)
  assert.equal(capped.get('ses_cap').running.length, 50)
  assert.equal(capped.get('ses_cap').running[0].id, 'sh_r_0')
  assert.equal(capped.get('ses_cap').running[49].id, 'sh_r_49')
  assert.equal(capped.get('ses_cap').ended.length, 20)
  assert.equal(capped.get('ses_cap').ended[0].id, 'sh_e_5')
  assert.equal(capped.get('ses_cap').ended[19].id, 'sh_e_24')
})

test('isCompactCommand and v1/v2 compaction mapping follow the cross-client divider contract', () => {
  for (const cmd of ['/compact', '  /compact  ', '/COMPACT focus on tests', '/compact\nkeep open tasks']) {
    assert.equal(isCompactCommand(cmd), true, `expected compact command: ${JSON.stringify(cmd)}`)
  }
  for (const plain of ['', ' ', '/compactfoo', '/compaction', '/compact-other', 'please run /compact']) {
    assert.equal(isCompactCommand(plain), false, `must not match as compact command: ${JSON.stringify(plain)}`)
  }
  assert.deepEqual(compactionNotice({ auto: true }), { role: 'system', kind: 'notice', text: COMPACTED_NOTICE, compact: { trigger: 'auto' } })
  assert.deepEqual(compactionNotice({ auto: false }), { role: 'system', kind: 'notice', text: COMPACTED_NOTICE, compact: { trigger: 'manual' } })
  assert.deepEqual(compactionNotice({ reason: 'unknown' }), { role: 'system', kind: 'notice', text: COMPACTED_NOTICE, compact: {} })

  // v2 user rows containing raw /compact without files become COMPACT_NOTICE; context-wrapped /compact and /compactfoo stay user text bubbles.
  const v2Cmd = messageItems({ type: 'user', time: { created: T }, text: '/compact preserve tasks' }, 10)
  assert.deepEqual(v2Cmd.map((i) => [i.role, i.kind, i.text]), [['system', 'notice', COMPACT_NOTICE]])
  const v2Wrapped = messageItems({ type: 'user', time: { created: T }, text: promptWithContext('/compact preserve tasks', 'ctx') }, 11)
  assert.deepEqual(v2Wrapped.map((i) => [i.role, i.kind, i.text]), [['user', 'text', '/compact preserve tasks']])
  const v2Foo = messageItems({ type: 'user', time: { created: T }, text: '/compactfoo' }, 12)
  assert.deepEqual(v2Foo.map((i) => [i.role, i.kind, i.text]), [['user', 'text', '/compactfoo']])

  // v1 compaction parts on both assistant and user rows map to the standard compaction divider without incrementing userCount,
  // while context-wrapped /compact user rows remain ordinary user messages and keep userOrdinal aligned.
  const messages = [
    { id: 'u1', time_created: T, data: JSON.stringify({ role: 'user', time: { created: T } }) },
    { id: 'c1', time_created: T + 1, data: JSON.stringify({ role: 'user', time: { created: T + 1 } }) },
    { id: 'a1', time_created: T + 2, data: JSON.stringify({ role: 'assistant', time: { created: T + 2 } }) },
    { id: 'u2', time_created: T + 3, data: JSON.stringify({ role: 'user', time: { created: T + 3 } }) },
    { id: 'u3', time_created: T + 4, data: JSON.stringify({ role: 'user', time: { created: T + 4 } }) },
  ]
  const parts = new Map([
    ['u1', [{ data: JSON.stringify({ type: 'text', text: 'first' }) }]],
    ['c1', [{ data: JSON.stringify({ type: 'compaction', auto: false }) }]],
    ['a1', [
      { data: JSON.stringify({ type: 'compaction', auto: true }) },
      { data: JSON.stringify({ type: 'compaction' }) },
      { data: JSON.stringify({ type: 'text', text: 'summary done' }) },
    ]],
    ['u2', [{ data: JSON.stringify({ type: 'text', text: promptWithContext('/compact\nmultiline', 'ctx') }) }]],
    ['u3', [{ data: JSON.stringify({ type: 'text', text: 'third' }) }]],
  ])
  const v1 = v1SessionItems(messages, parts, {
    clientMsgIdFor: (ordinal, txt) => (
      ordinal === 2 && txt === '/compact\nmultiline' ? 'cm_v1_2'
        : ordinal === 3 && txt === 'third' ? 'cm_v1_3'
          : undefined
    ),
  })
  assert.equal(v1.userCount, 3)
  assert.deepEqual(
    v1.items.map((i) => [i.role, i.kind, i.text, i.compact, i.client_msg_id]),
    [
      ['user', 'text', 'first', undefined, undefined],
      ['system', 'notice', COMPACTED_NOTICE, { trigger: 'manual' }, undefined],
      ['system', 'notice', COMPACTED_NOTICE, { trigger: 'auto' }, undefined],
      ['system', 'notice', COMPACTED_NOTICE, {}, undefined],
      ['assistant', 'text', 'summary done', undefined, undefined],
      ['user', 'text', '/compact\nmultiline', undefined, 'cm_v1_2'],
      ['user', 'text', 'third', undefined, 'cm_v1_3'],
    ],
  )
})
