// Realistic fake `agy acp` process for stale-shell E2E tests.
// On Turn 1, allocates a real Linux PTY (via Python pty.openpty) so child processes have a genuine
// `/dev/pts/*` stdin fd, writes a real `transcript.jsonl` with a completed `PLANNER_RESPONSE DONE`,
// and holds `session/prompt` open until `session/cancel` arrives. On `session/cancel`, terminates
// the child process group and settles the held prompt with `{ stopReason: "cancelled" }`.
import { spawn } from 'node:child_process'
import { appendFileSync, mkdirSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { createInterface } from 'node:readline'
import { pathToFileURL } from 'node:url'

const args = process.argv.slice(2)
const argVal = (flag, fallback = '') => {
  const i = args.indexOf(flag)
  return i >= 0 && i + 1 < args.length ? args[i + 1] : fallback
}

const recordFile = argVal('--record')
const sessionId = argVal('--session', '0c7d2c4e-5b1a-4f3e-9a6d-2f8b1c3d4e5f')
const agyDir = argVal('--agy-dir')
// Scenarios: 'zombie-only' | 'mixed-agent' | 'mixed-active-shell' | 'unknown-start-mixed'
//          | 'sole-unknown-start' | 'wrong-cwd-pty' | 'missing-log' | 'silent-sleep' | 'silent-node' | 'silent-python'
const scenario = argVal('--scenario', 'zombie-only')
const cmd = args.find((a) => a === 'models' || a === 'acp')

const logEvent = (obj) => {
  if (recordFile) appendFileSync(recordFile, `${JSON.stringify(obj)}\n`)
}

if (cmd === 'models') {
  console.log('gemini-2.5-pro\tGemini 2.5 Pro')
  process.exit(0)
}

logEvent({ started: process.pid })

const send = (obj) => process.stdout.write(`${JSON.stringify(obj)}\n`)
const answer = (id, result) => send({ jsonrpc: '2.0', id, result })
const children = new Set()
let heldPromptId = null
let promptCount = 0
let sessionCwd = process.cwd()

function killChildren() {
  for (const child of [...children]) {
    children.delete(child)
    try { child.kill('SIGTERM') } catch {}
    try { child.kill('SIGKILL') } catch {}
    logEvent({ killedChild: child.pid })
  }
}

process.on('SIGTERM', () => { killChildren(); process.exit(0) })
process.on('exit', killChildren)

// Spawns `argv` attached to a genuine PTY slave on fd 0 so Linux /proc/<pid>/fd/0 -> /dev/pts/N.
// Keeps the PTY master open in the helper parent (blocking in waitpid with 0 CPU ticks) and emits
// the leaf child PID on stdout once started.
function spawnInPty(argv, logPath, createLog = true, childCwd = sessionCwd) {
  if (createLog) writeFileSync(logPath, '')
  const pyHelper = [
    'import json, os, pty, signal, subprocess, sys',
    'argv = json.loads(sys.argv[1])',
    'log_path = sys.argv[2]',
    'child_cwd = sys.argv[3]',
    'm, s = pty.openpty()',
    'out_fd = os.open(log_path, os.O_WRONLY | os.O_APPEND) if os.path.exists(log_path) else os.open(os.devnull, os.O_WRONLY)',
    'p = subprocess.Popen(argv, stdin=s, stdout=out_fd, stderr=out_fd, cwd=child_cwd, close_fds=True)',
    'os.close(s)',
    'os.close(out_fd)',
    'def stop(_sig, _frm):',
    '    try: p.kill()',
    '    except Exception: pass',
    '    os._exit(0)',
    'signal.signal(signal.SIGTERM, stop)',
    'sys.stdout.write(str(p.pid) + "\\n")',
    'sys.stdout.flush()',
    'p.wait()',
    'os.close(m)',
  ].join('\n')

  const helper = spawn('python3', ['-c', pyHelper, JSON.stringify(argv), logPath, childCwd], {
    stdio: ['ignore', 'pipe', 'ignore'],
  })
  children.add(helper)
  helper.on('exit', () => children.delete(helper))
  createInterface({ input: helper.stdout }).once('line', (line) => {
    const leafPid = Number(line.trim())
    if (Number.isInteger(leafPid) && leafPid > 0) {
      logEvent({ spawnedChild: leafPid, helperPid: helper.pid, logPath })
    }
  })
  return helper
}

function writeTurn1Transcript() {
  const brainDir = join(agyDir, 'brain', sessionId)
  const logsDir = join(brainDir, '.system_generated', 'logs')
  const tasksDir = join(brainDir, '.system_generated', 'tasks')
  mkdirSync(logsDir, { recursive: true })
  mkdirSync(tasksDir, { recursive: true })

  const taskLog = join(tasksDir, 'task-7132.log')
  let commandLine = 'head -n 55 $(find /tmp/nonexistent -name "missing.md" | head -n 1)'
  if (scenario === 'silent-sleep') {
    commandLine = 'sh -c "sleep 3600"'
    spawnInPty(['sh', '-c', 'sleep 3600'], taskLog, true)
  } else if (scenario === 'silent-node') {
    commandLine = 'node long-running-test.js'
    spawnInPty([process.execPath, '-e', 'setInterval(()=>{}, 10000)'], taskLog, true)
  } else if (scenario === 'silent-python') {
    commandLine = 'python3 -m pytest'
    spawnInPty(['python3', '-c', 'import time; time.sleep(3600)'], taskLog, true)
  } else if (scenario === 'missing-log') {
    spawnInPty(['head', '-n', '55'], taskLog, false)
  } else if (scenario === 'wrong-cwd-pty') {
    spawnInPty(['head', '-n', '55'], taskLog, true, '/tmp')
  } else {
    spawnInPty(['head', '-n', '55'], taskLog, true)
  }

  const nowIso = new Date().toISOString()
  const toolCalls = [{ name: 'run_command', args: { CommandLine: commandLine } }]
  const genericSteps = [
    {
      step_index: 2,
      type: 'GENERIC',
      status: 'RUNNING',
      ...(scenario === 'sole-unknown-start' ? {} : { created_at: nowIso }),
      content: `${scenario === 'sole-unknown-start' ? '' : `Created At: ${nowIso}\n`}Tool is running as a background task with task id: ${sessionId}/task-7132\nTask Description: Run background shell\nTask logs are available at: ${pathToFileURL(taskLog).href}`,
    },
  ]

  if (scenario === 'mixed-agent') {
    toolCalls.push({ name: 'invoke_subagent', args: { Role: 'Code Reviewer' } })
    genericSteps.push({
      step_index: 3,
      type: 'GENERIC',
      status: 'RUNNING',
      created_at: nowIso,
      content: `Created At: ${nowIso}\nTool is running as a background task with task id: ${sessionId}/task-7133\nTask Description: Subagent 22222222-2222-4333-8444-555555555555`,
    })
  } else if (scenario === 'mixed-active-shell') {
    const activeLog = join(tasksDir, 'task-7133.log')
    writeFileSync(activeLog, 'build output line 1\n')
    toolCalls.push({ name: 'run_command', args: { CommandLine: 'cat /tmp/active-work' } })
    genericSteps.push({
      step_index: 3,
      type: 'GENERIC',
      status: 'RUNNING',
      created_at: nowIso,
      content: `Created At: ${nowIso}\nTool is running as a background task with task id: ${sessionId}/task-7133\nTask Description: Active output shell\nTask logs are available at: ${pathToFileURL(activeLog).href}`,
    })
  } else if (scenario === 'unknown-start-mixed') {
    toolCalls.push({ name: 'invoke_subagent', args: { Role: 'Unstamped Worker' } })
    genericSteps.push({
      step_index: 3,
      type: 'GENERIC',
      status: 'RUNNING',
      // Deliberately omit created_at so started_at is missing/unparseable!
      content: `Tool is running as a background task with task id: ${sessionId}/task-7133\nTask Description: Subagent 22222222-2222-4333-8444-555555555555`,
    })
  }

  const replyStepIndex = 2 + genericSteps.length
  const steps = [
    { step_index: 0, type: 'USER_INPUT', source: 'USER_EXPLICIT', status: 'DONE', created_at: nowIso, content: 'turn 1' },
    { step_index: 1, type: 'PLANNER_RESPONSE', source: 'MODEL', status: 'DONE', created_at: nowIso, tool_calls: toolCalls },
    ...genericSteps,
    { step_index: replyStepIndex, type: 'PLANNER_RESPONSE', source: 'MODEL', status: 'DONE', created_at: nowIso, content: 'Turn 1 foreground reply finished.' },
  ]
  writeFileSync(join(logsDir, 'transcript.jsonl'), steps.map((s) => JSON.stringify(s)).join('\n') + '\n')
}

function appendTurn2Transcript(text) {
  const logsDir = join(agyDir, 'brain', sessionId, '.system_generated', 'logs')
  const nowIso = new Date().toISOString()
  const extra = [
    { step_index: 10, type: 'USER_INPUT', source: 'USER_EXPLICIT', status: 'DONE', created_at: nowIso, content: text },
    { step_index: 11, type: 'PLANNER_RESPONSE', source: 'MODEL', status: 'DONE', created_at: nowIso, content: `Turn 2 answered: ${text}` },
  ]
  appendFileSync(join(logsDir, 'transcript.jsonl'), extra.map((s) => JSON.stringify(s)).join('\n') + '\n')
}

const input = createInterface({ input: process.stdin })
input.on('close', () => { killChildren(); process.exit(0) })
input.on('line', (line) => {
  const trimmed = line.trim()
  if (!trimmed) return
  const msg = JSON.parse(trimmed)
  logEvent(msg)
  const { id, method, params } = msg

  if (method === 'session/cancel') {
    killChildren()
    if (heldPromptId !== null) {
      const replyId = heldPromptId
      heldPromptId = null
      answer(replyId, { stopReason: 'cancelled' })
    }
    return
  }
  if (id === undefined) return
  if (method === 'initialize') return answer(id, { protocolVersion: 1, agentInfo: { version: 'test' } })
  if (method === 'session/new' || method === 'session/resume') {
    if (typeof params?.cwd === 'string' && params.cwd) sessionCwd = params.cwd
    return answer(id, {
      sessionId: params?.sessionId || sessionId,
      models: { availableModels: [{ modelId: 'gemini-2.5-pro', name: 'Gemini 2.5 Pro' }], currentModelId: 'gemini-2.5-pro' },
    })
  }
  if (method === 'session/set_model' || method === 'session/set_mode' || method === 'session/set_config_option' || method === 'session/close') {
    return answer(id, {})
  }
  if (method === 'session/prompt') {
    promptCount++
    const promptText = (params?.prompt || []).find((b) => b?.type === 'text')?.text || ''
    if (promptCount === 1) {
      writeTurn1Transcript()
      send({
        jsonrpc: '2.0',
        method: 'session/update',
        params: {
          sessionId: params.sessionId,
          update: { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: 'Turn 1 foreground reply finished.' } },
        },
      })
      heldPromptId = id
      return
    }
    appendTurn2Transcript(promptText)
    send({
      jsonrpc: '2.0',
      method: 'session/update',
      params: {
        sessionId: params.sessionId,
        update: { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: `Turn 2 answered: ${promptText}` } },
      },
    })
    answer(id, { stopReason: 'end_turn' })
  }
})
