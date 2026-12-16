import assert from 'node:assert/strict'
import { closeSync, constants, mkdirSync, mkdtempSync, openSync, realpathSync, renameSync, rmSync, symlinkSync, unlinkSync, utimesSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { Writable } from 'node:stream'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { pathToFileURL } from 'node:url'
import { AgyAcpClient } from '../lib/acp.js'
import { extractBackground, validateTaskLogPath } from '../lib/background.js'
import { isForegroundReplyTerminal } from '../lib/runtime.js'
import {
  createStaleShellTracker,
  DEFAULT_STALE_SHELL_POLICY,
  DEFAULT_STALE_SHELL_SILENCE_MS,
  formatStaleShellLog,
  inspectAcpProcessTree,
  isTtyStdinBlocked,
  MIN_STALE_SHELL_SILENCE_MS,
  readDirectChildren,
  resolveStaleShellConfig,
  sampleLogFile,
  verifyOpenedLogFd,
  verifyTtyStdinDeadlock,
} from '../lib/stale-shell.js'

const CONV = '11111111-2222-4333-8444-555555555555'
const STARTED = '2026-12-08T01:00:00Z'

function makeTempBrain(t) {
  const root = mkdtempSync(join(tmpdir(), 'agy-stale-shell-unit-'))
  const brainDir = join(root, 'brain', CONV)
  const tasksDir = join(brainDir, '.system_generated', 'tasks')
  mkdirSync(tasksDir, { recursive: true })
  t.after(() => rmSync(root, { recursive: true, force: true }))
  return { root, brainDir, tasksDir }
}

function makeProcTree(rootPid, entries) {
  const nodes = new Map()
  for (const e of entries) {
    nodes.set(e.pid, {
      pid: e.pid,
      state: e.state ?? 'S',
      cpuTicks: e.cpuTicks ?? 0,
      startTime: e.startTime ?? '1000',
      fd0: e.fd0 ?? '/dev/pts/10',
      wchan: e.wchan ?? 'n_tty_read',
      cwd: e.cwd ?? '/tmp',
      ttyStdinBlocked: e.ttyStdinBlocked ?? true,
      isLeaf: e.isLeaf ?? true,
    })
  }
  return { supported: true, rootPid, nodes }
}

test('background.js extracts matchedTool, isDaemon, and path-validated output_file', (t) => {
  const { root, brainDir, tasksDir } = makeTempBrain(t)
  const log1 = join(tasksDir, 'task-1.log')
  const log2 = join(tasksDir, 'task-2.log')
  const log3 = join(tasksDir, 'task-3.log')
  const outsideFile = join(root, 'secret.txt')
  writeFileSync(log1, '')
  writeFileSync(outsideFile, 'secret')
  // task-2.log intentionally not created yet (announced before creation)
  // task-3.log is a symlink pointing outside the brain directory
  symlinkSync(outsideFile, log3)

  const steps = [
    {
      step_index: 0,
      type: 'PLANNER_RESPONSE',
      created_at: STARTED,
      tool_calls: [
        { name: 'run_command', args: { CommandLine: 'head -n 55' } },
        { name: 'run_command', args: { CommandLine: 'npm run dev', IsDaemon: true } },
        { name: 'run_command', args: { CommandLine: 'cat', IsDaemon: '"true"' } },
        { name: 'schedule', args: { CronExpression: '*/5 * * * *', IsDaemon: true } },
        { name: 'run_workflow', args: { Description: 'wf' } },
        { name: 'invoke_subagent', args: { Role: 'helper' } },
      ],
    },
    {
      step_index: 1,
      type: 'GENERIC',
      status: 'RUNNING',
      created_at: STARTED,
      content: `Tool is running as a background task with task id: ${CONV}/task-1\nTask Description: Read head\nTask logs are available at: ${pathToFileURL(log1).href}`,
    },
    {
      step_index: 2,
      type: 'GENERIC',
      status: 'RUNNING',
      created_at: STARTED,
      content: `Tool is running as a background task with task id: ${CONV}/task-2\nTask Description: Dev server\nTask logs are available at: ${pathToFileURL(log2).href}`,
    },
    {
      step_index: 3,
      type: 'GENERIC',
      status: 'RUNNING',
      created_at: STARTED,
      content: `Tool is running as a background task with task id: ${CONV}/task-3\nTask Description: Symlink log\nTask logs are available at: ${pathToFileURL(log3).href}`,
    },
    {
      step_index: 4,
      type: 'GENERIC',
      status: 'RUNNING',
      created_at: STARTED,
      content: `Tool is running as a background task with task id: ${CONV}/task-4\nTask Description: Cron job`,
    },
    {
      step_index: 5,
      type: 'GENERIC',
      status: 'RUNNING',
      created_at: STARTED,
      content: `Tool is running as a background task with task id: ${CONV}/task-5\nTask Description: Workflow`,
    },
    {
      step_index: 6,
      type: 'GENERIC',
      status: 'RUNNING',
      created_at: STARTED,
      content: `Tool is running as a background task with task id: ${CONV}/task-6\nTask Description: Subagent 22222222-2222-4333-8444-555555555555`,
    },
    {
      step_index: 9,
      type: 'GENERIC',
      status: 'RUNNING',
      created_at: STARTED,
      content: `Tool is running as a background task with task id: ${CONV}/task-9\nTask Description: Unknown\nTask logs are available at: ${pathToFileURL(join(tasksDir, '..', '..', 'secret.txt')).href}`,
    },
  ]

  const res = extractBackground(steps, CONV, Number.NaN, { brainDir })
  assert.equal(res.running.length, 7)
  assert.equal(res.running[0].output_file, log1)
  assert.deepEqual(res.meta.get(`${CONV}/task-1`), { matchedTool: 'run_command', isDaemon: false, outputFile: log1 })
  assert.equal(res.running[1].output_file, log2)
  assert.deepEqual(res.meta.get(`${CONV}/task-2`), { matchedTool: 'run_command', isDaemon: true, outputFile: log2 })
  assert.equal(res.running[2].output_file, undefined)
  assert.deepEqual(res.meta.get(`${CONV}/task-3`), { matchedTool: 'run_command', isDaemon: true, outputFile: '' })
  assert.deepEqual(res.meta.get(`${CONV}/task-4`), { matchedTool: 'schedule', isDaemon: true, outputFile: '' })
  assert.deepEqual(res.meta.get(`${CONV}/task-5`), { matchedTool: 'run_workflow', isDaemon: false, outputFile: '' })
  assert.deepEqual(res.meta.get(`${CONV}/task-6`), { matchedTool: 'invoke_subagent', isDaemon: false, outputFile: '' })
  assert.equal(res.running[6].output_file, undefined)
  assert.deepEqual(res.meta.get(`${CONV}/task-9`), { matchedTool: '', isDaemon: false, outputFile: '' })
})

test('validateTaskLogPath blocks traversal, wrong task, foreign host, symlinked dirs, and non-regular files', (t) => {
  const { root, brainDir, tasksDir } = makeTempBrain(t)
  const validPath = join(tasksDir, 'task-7.log')
  writeFileSync(validPath, '')
  assert.equal(validateTaskLogPath(pathToFileURL(validPath).href, brainDir, 'task-7'), validPath)
  assert.equal(validateTaskLogPath(validPath, brainDir, 'task-7'), validPath)
  assert.equal(validateTaskLogPath(pathToFileURL(validPath).href, brainDir, 'task-8'), '')
  assert.equal(validateTaskLogPath(`file://${tasksDir}/../../etc/passwd`, brainDir, 'task-7'), '')
  assert.equal(validateTaskLogPath(`file://evil.example${validPath}`, brainDir, 'task-7'), '')
  assert.equal(validateTaskLogPath('.system_generated/tasks/task-7.log', brainDir, 'task-7'), '')
  const dirAsLog = join(tasksDir, 'task-9.log')
  mkdirSync(dirAsLog)
  assert.equal(validateTaskLogPath(pathToFileURL(dirAsLog).href, brainDir, 'task-9'), '')

  const brain2 = join(root, 'brain', '22222222-2222-4333-8444-555555555555')
  mkdirSync(join(brain2, '.system_generated'), { recursive: true })
  const extDir = join(root, 'ext-tasks')
  mkdirSync(extDir)
  writeFileSync(join(extDir, 'task-1.log'), '')
  symlinkSync(extDir, join(brain2, '.system_generated', 'tasks'))
  assert.equal(validateTaskLogPath(pathToFileURL(join(brain2, '.system_generated', 'tasks', 'task-1.log')).href, brain2, 'task-1'), '')
})

test('sampleLogFile re-validates every segment on every sample and rejects post-validation parent or leaf symlink swaps', (t) => {
  const { root, brainDir, tasksDir } = makeTempBrain(t)
  const logPath = join(tasksDir, 'task-1.log')
  writeFileSync(logPath, '')

  // Initial valid sample succeeds
  const s1 = sampleLogFile(logPath, brainDir)
  assert.equal(s1.ok, true)
  assert.equal(s1.exists, true)
  assert.equal(s1.size, 0)

  // Race 1: replace task-1.log with a symlink to an external file -> immediately rejected (O_NOFOLLOW)
  const extDir = join(root, 'outside')
  mkdirSync(extDir)
  const extLog = join(extDir, 'task-1.log')
  writeFileSync(extLog, '')
  unlinkSync(logPath)
  symlinkSync(extLog, logPath)
  assert.deepEqual(sampleLogFile(logPath, brainDir), { ok: false, exists: false })

  // Restore regular file -> valid again
  unlinkSync(logPath)
  writeFileSync(logPath, '')
  assert.equal(sampleLogFile(logPath, brainDir).ok, true)

  // Race 2: replace parent .system_generated/tasks with symlink pointing outside brainDir -> immediately rejected!
  const backupTasks = join(root, 'tasks-backup')
  renameSync(tasksDir, backupTasks)
  symlinkSync(extDir, tasksDir)
  assert.deepEqual(sampleLogFile(logPath, brainDir), { ok: false, exists: false })

  // Atomic kernel check via /proc/self/fd/<fd> on Linux defeats parent-directory ABA symlink swaps!
  if (process.platform === 'linux') {
    const realBrain = realpathSync(brainDir)
    const outsideFd = openSync(extLog, constants.O_RDONLY)
    try {
      assert.equal(verifyOpenedLogFd(outsideFd, realBrain, 'task-1.log'), false, 'open fd pointing outside trustedBrainDir must be rejected even with matching basename')
    } finally {
      closeSync(outsideFd)
    }
    unlinkSync(tasksDir)
    renameSync(backupTasks, tasksDir)
    const insideFd = openSync(logPath, constants.O_RDONLY)
    try {
      assert.equal(verifyOpenedLogFd(insideFd, realBrain, 'task-1.log'), true, 'canonical in-root task log fd must pass')
    } finally {
      closeSync(insideFd)
    }
  }
})

test('readDirectChildren fails closed on missing or unreadable /proc/<pid>/task/*/children', (t) => {
  const fakeProc = mkdtempSync(join(tmpdir(), 'agy-fake-proc-'))
  t.after(() => rmSync(fakeProc, { recursive: true, force: true }))

  // Missing task dir
  assert.deepEqual(readDirectChildren(100, fakeProc), { ok: false, kids: [] })
  assert.deepEqual(inspectAcpProcessTree(100, fakeProc), { supported: false })

  // Empty task dir (no threads) -> fail closed
  mkdirSync(join(fakeProc, '100', 'task'), { recursive: true })
  assert.deepEqual(readDirectChildren(100, fakeProc), { ok: false, kids: [] })

  // Thread dir present, but children file missing -> fail closed (never silently ignore!)
  mkdirSync(join(fakeProc, '100', 'task', '100'), { recursive: true })
  assert.deepEqual(readDirectChildren(100, fakeProc), { ok: false, kids: [] })
  assert.deepEqual(inspectAcpProcessTree(100, fakeProc), { supported: false })
})

test('shared ACP worker (acpSessionCount !== 1) and leaf cwd mismatch fail closed without cancelling', (t) => {
  const { root, brainDir, tasksDir } = makeTempBrain(t)
  const sessionCwd = join(root, 'workspace-a')
  const otherCwd = join(root, 'workspace-b')
  mkdirSync(sessionCwd, { recursive: true })
  mkdirSync(otherCwd, { recursive: true })
  const logPath = join(tasksDir, 'task-1.log')
  writeFileSync(logPath, '')
  const task = { id: `${CONV}/task-1`, kind: 'shell', started_at: STARTED, command: 'head -n 55', output_file: logPath }
  const meta = new Map([[task.id, { matchedTool: 'run_command', isDaemon: false, outputFile: logPath }]])

  // Case 1: shared ACP worker with 2 loaded sessions -> 100% fail-closed to warn even with matching TTY leaf!
  {
    let now = 1_800_000_000_000
    const tracker = createStaleShellTracker({
      policy: 'cancel_stale_shell',
      silenceMs: 60_000,
      now: () => now,
      inspectProcessTree: (pid) => makeProcTree(pid, [{ pid: 8100, cwd: realpathSync(sessionCwd) }]),
    })
    tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 2, foregroundTerminal: true, probe: true })
    now += 65_000
    tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 2, foregroundTerminal: true, probe: true })
    now += 10_000
    const v = tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 2, foregroundTerminal: true, probe: true })
    assert.equal(v.action, 'keep', 'shared ACP worker (acpSessionCount=2) must never cancel')
  }

  // Case 2: dedicated ACP worker (acpSessionCount=1), but leaf process cwd is in another workspace -> fail-closed!
  {
    let now = 1_800_000_000_000
    const tracker = createStaleShellTracker({
      policy: 'cancel_stale_shell',
      silenceMs: 60_000,
      now: () => now,
      inspectProcessTree: (pid) => makeProcTree(pid, [{ pid: 8101, cwd: realpathSync(otherCwd) }]),
    })
    tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    now += 65_000
    tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    now += 10_000
    const v = tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    assert.equal(v.action, 'keep', 'leaf cwd outside sessionCwd must fail closed without cancel')
  }

  // Case 3: missing/blank/nonexistent sessionCwd fails closed (even when snapshots are invalid!)
  {
    const outsideSnap = makeProcTree(5000, [{ pid: 43, cwd: '/outside' }])
    for (const badCwd of ['', '   ', undefined, join(root, 'does-not-exist')]) {
      const res = verifyTtyStdinDeadlock(outsideSnap, outsideSnap, badCwd)
      assert.equal(res.ok, false, `bad sessionCwd=${JSON.stringify(badCwd)} must fail closed`)
      assert.equal(res.reason, 'invalid_session_cwd')
      const resInvalidSnap = verifyTtyStdinDeadlock(null, { supported: false }, badCwd)
      assert.equal(resInvalidSnap.ok, false, `invalid snap + bad sessionCwd=${JSON.stringify(badCwd)} must fail closed`)
      assert.equal(resInvalidSnap.reason, 'invalid_session_cwd')
    }

    let now = 1_800_000_000_000
    const tracker = createStaleShellTracker({
      policy: 'cancel_stale_shell',
      silenceMs: 60_000,
      now: () => now,
      inspectProcessTree: (pid) => makeProcTree(pid, [{ pid: 8103, cwd: '/outside' }]),
    })
    tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd: '', acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    now += 65_000
    tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd: '', acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    now += 10_000
    const v = tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd: '', acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    assert.equal(v.action, 'keep', 'missing runtime sessionCwd must fail closed without cancelling')
  }

  // Case 4: sole RUNNING task with missing/invalid started_at stays alive and immediately clears prior stalled state even inside 5s poll throttle window
  {
    let now = 1_800_000_000_000
    const tracker = createStaleShellTracker({
      policy: 'cancel_stale_shell',
      silenceMs: 60_000,
      pollSampleMs: 5_000,
      now: () => now,
      inspectProcessTree: (pid) => makeProcTree(pid, [{ pid: 8102, cwd: realpathSync(sessionCwd) }]),
    })
    // First drive task to stalled: true and record a poll sample timestamp (probe: false)
    tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    now += 65_000
    tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    now += 5_000
    const stalledPoll = tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: false })
    assert.equal(stalledPoll.stalled, true)
    assert.ok(tracker.stalledSinceOf(CONV) > 0)

    // Within 5s poll throttle window (+1s), replace with sole unknown-start task (probe: false) -> must IMMEDIATELY clear stalled!
    now += 1_000
    const unknownTask = { id: `${CONV}/task-99`, kind: 'shell', command: 'head -n 55', output_file: logPath }
    const v = tracker.evaluate(CONV, { running: [unknownTask], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, hasUnknownStartTask: true, foregroundTerminal: true, probe: false })
    assert.equal(v.alive, true, 'sole unknown-start RUNNING task must stay alive')
    assert.equal(v.stalled, false, 'unknown-start task inside 5s poll throttle must clear prior stalled state immediately')
    assert.equal(v.stalledChanged, true)
    assert.equal(v.action, 'keep')
    assert.equal(tracker.stalledSinceOf(CONV), 0)
  }
})

test('missing log file (ENOENT) fails closed across repeated probes and never triggers stalled or cancel', (t) => {
  const { brainDir, tasksDir } = makeTempBrain(t)
  const missingLog = join(tasksDir, 'task-1.log')
  // Do NOT create missingLog!
  assert.deepEqual(sampleLogFile(missingLog, brainDir), { ok: false, exists: false })

  let now = 1_800_000_000_000
  const tracker = createStaleShellTracker({
    policy: 'cancel_stale_shell',
    silenceMs: 60_000,
    now: () => now,
    inspectProcessTree: (pid) => makeProcTree(pid, [{ pid: 9001 }]),
  })
  const task = { id: `${CONV}/task-1`, kind: 'shell', started_at: STARTED, command: 'head -n 55', output_file: missingLog }
  const meta = new Map([[task.id, { matchedTool: 'run_command', isDaemon: false, outputFile: missingLog }]])

  for (let i = 0; i < 4; i++) {
    const v = tracker.evaluate(CONV, { running: [task], meta, brainDir, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    assert.equal(v.stalled, false, `probe ${i}: ENOENT must never mark stalled`)
    assert.equal(v.action, 'keep', `probe ${i}: ENOENT must never trigger cancel`)
    assert.equal(tracker.stalledSinceOf(CONV), 0)
    now += 120_000
  }
})

test('resolveStaleShellConfig fails closed on invalid env and option values', () => {
  const def = resolveStaleShellConfig({}, {})
  assert.equal(def.policy, DEFAULT_STALE_SHELL_POLICY)
  assert.equal(def.silenceMs, DEFAULT_STALE_SHELL_SILENCE_MS)
  assert.equal(def.zeroByteOnly, true)

  for (const bad of ['unblock_queue', 'kill', 'invalid', '', 42, null]) {
    assert.equal(resolveStaleShellConfig({ policy: bad }, {}).policy, 'warn')
    assert.equal(resolveStaleShellConfig({}, { PERSONA_AGY_STALE_SHELL_POLICY: String(bad) }).policy, 'warn')
  }

  for (const bad of [0, -100, 1000, MIN_STALE_SHELL_SILENCE_MS - 1, '59999', 'nope', '', NaN, Infinity]) {
    assert.equal(resolveStaleShellConfig({ silenceMs: bad }, {}).silenceMs, DEFAULT_STALE_SHELL_SILENCE_MS)
  }
  assert.equal(resolveStaleShellConfig({}, { PERSONA_AGY_STALE_SHELL_SILENCE_MS: '5000' }).silenceMs, DEFAULT_STALE_SHELL_SILENCE_MS)

  const optIn = resolveStaleShellConfig({}, {
    PERSONA_AGY_STALE_SHELL_POLICY: '  CANCEL_STALE_SHELL ',
    PERSONA_AGY_STALE_SHELL_SILENCE_MS: '60000',
    PERSONA_AGY_STALE_SHELL_ZERO_BYTE_ONLY: 'false',
  })
  assert.equal(optIn.policy, 'cancel_stale_shell')
  assert.equal(optIn.silenceMs, 60_000)
  assert.equal(optIn.zeroByteOnly, false)
  assert.equal(resolveStaleShellConfig({}, { PERSONA_AGY_STALE_SHELL_ZERO_BYTE_ONLY: 'maybe' }).zeroByteOnly, true)
})

test('isTtyStdinBlocked and verifyTtyStdinDeadlock require native TTY read + S state + 0 CPU delta across entire subtree', () => {
  // Positive: explicit n_tty_read / tty_read on /dev/pts/* or /dev/tty*
  assert.equal(isTtyStdinBlocked('/dev/pts/12', 'S', 'n_tty_read', '', 0), true)
  assert.equal(isTtyStdinBlocked('/dev/tty1', 'S', 'tty_read', '', 0), true)
  // Positive: hardened kernel wchan='0' + SYS_read(0, ...) on x64 (0) / arm64 (63)
  assert.equal(isTtyStdinBlocked('/dev/pts/47', 'S', '0', '0 0x0 0x7ffd 0x2000', 0), true)
  assert.equal(isTtyStdinBlocked('/dev/pts/47', 'S', '0', '63 0x0 0x7ffd 0x2000', 63), true)

  // Negatives: pipe stdin, /dev/null, running state, sleep/epoll/futex/wait4, reading non-stdin fd
  assert.equal(isTtyStdinBlocked('pipe:[12345]', 'S', 'n_tty_read', '', 0), false)
  assert.equal(isTtyStdinBlocked('/dev/null', 'S', '0', '0 0x0 0x7ffd 0x2000', 0), false)
  assert.equal(isTtyStdinBlocked('/dev/pts/12', 'R', 'n_tty_read', '', 0), false)
  assert.equal(isTtyStdinBlocked('/dev/pts/12', 'S', 'hrtimer_nanosleep', '35 0x7fff', 0), false)
  assert.equal(isTtyStdinBlocked('/dev/pts/12', 'S', 'ep_poll', '281 0xd', 0), false)
  assert.equal(isTtyStdinBlocked('/dev/pts/12', 'S', 'futex_wait_queue_me', '202 0x1', 0), false)
  assert.equal(isTtyStdinBlocked('/dev/pts/12', 'S', '0', '281 0xd 0x7ffe', 0), false)
  assert.equal(isTtyStdinBlocked('/dev/pts/12', 'S', '0', '61 0xffffffff', 0), false)
  assert.equal(isTtyStdinBlocked('/dev/pts/12', 'S', '0', '0 0x3 0x7ffd 0x2000', 0), false)

  // verifyTtyStdinDeadlock positive: parent sh (waiting, non-leaf, 0 delta) + child head (leaf, TTY blocked, 0 delta)
  const snap1 = makeProcTree(5000, [
    { pid: 5001, isLeaf: false, ttyStdinBlocked: false, wchan: 'do_wait', cpuTicks: 4 },
    { pid: 5002, isLeaf: true, ttyStdinBlocked: true, wchan: 'n_tty_read', cpuTicks: 2, cwd: realpathSync(tmpdir()) },
  ])
  const snap2 = makeProcTree(5000, [
    { pid: 5001, isLeaf: false, ttyStdinBlocked: false, wchan: 'do_wait', cpuTicks: 4 },
    { pid: 5002, isLeaf: true, ttyStdinBlocked: true, wchan: 'n_tty_read', cpuTicks: 2, cwd: realpathSync(tmpdir()) },
  ])
  assert.deepEqual(verifyTtyStdinDeadlock(snap1, snap2, tmpdir()), { ok: true, blockedPids: [5002] })

  // Negatives: CPU ticks grew, unsupported OS, non-TTY leaf (sleep/node/pytest), startTime mismatch, extra leaf
  const cpuGrew = makeProcTree(5000, [
    { pid: 5001, isLeaf: false, ttyStdinBlocked: false, cpuTicks: 4 },
    { pid: 5002, isLeaf: true, ttyStdinBlocked: true, cpuTicks: 3, cwd: realpathSync(tmpdir()) },
  ])
  assert.equal(verifyTtyStdinDeadlock(snap1, cpuGrew, tmpdir()).ok, false)
  assert.equal(verifyTtyStdinDeadlock({ supported: false }, snap2, tmpdir()).ok, false)

  const sleepTree = makeProcTree(5000, [{ pid: 5010, isLeaf: true, ttyStdinBlocked: false, wchan: 'hrtimer_nanosleep', cpuTicks: 0, cwd: realpathSync(tmpdir()) }])
  assert.equal(verifyTtyStdinDeadlock(sleepTree, sleepTree, tmpdir()).ok, false)

  const reusedPid = makeProcTree(5000, [
    { pid: 5001, isLeaf: false, ttyStdinBlocked: false, cpuTicks: 4 },
    { pid: 5002, isLeaf: true, ttyStdinBlocked: true, cpuTicks: 2, startTime: '9999', cwd: realpathSync(tmpdir()) },
  ])
  assert.equal(verifyTtyStdinDeadlock(snap1, reusedPid, tmpdir()).ok, false)
})

test('cancel_stale_shell fails closed to warn for silent healthy jobs (python3 -m pytest, node test, sh -c sleep 3600) lacking TTY deadlock evidence', (t) => {
  const { brainDir, tasksDir } = makeTempBrain(t)
  const logPath = join(tasksDir, 'task-1.log')
  writeFileSync(logPath, '')

  const silentHealthyCases = [
    { cmd: 'python3 -m pytest', tree: () => makeProcTree(5000, [{ pid: 6001, isLeaf: true, ttyStdinBlocked: false, wchan: 'futex_wait_queue_me', cpuTicks: 10 }]) },
    { cmd: 'node long-running-test.js', tree: () => makeProcTree(5000, [{ pid: 6002, isLeaf: true, ttyStdinBlocked: false, wchan: 'ep_poll', cpuTicks: 5 }]) },
    { cmd: 'sh -c "sleep 3600"', tree: () => makeProcTree(5000, [{ pid: 6003, isLeaf: false, ttyStdinBlocked: false }, { pid: 6004, isLeaf: true, ttyStdinBlocked: false, wchan: 'hrtimer_nanosleep' }]) },
    { cmd: 'python3 worker.py --wait', tree: () => ({ supported: false }) }, // non-Linux / unreadable /proc
  ]

  for (const tc of silentHealthyCases) {
    let now = 1_800_000_000_000
    const tracker = createStaleShellTracker({
      policy: 'cancel_stale_shell',
      silenceMs: 60_000,
      now: () => now,
      inspectProcessTree: tc.tree,
    })
    const task = { id: `${CONV}/task-1`, kind: 'shell', started_at: STARTED, command: tc.cmd, output_file: logPath }
    const meta = new Map([[task.id, { matchedTool: 'run_command', isDaemon: false, outputFile: logPath }]])

    tracker.evaluate(CONV, { running: [task], meta, brainDir, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    now += 65_000
    tracker.evaluate(CONV, { running: [task], meta, brainDir, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    now += 10_000
    const v = tracker.evaluate(CONV, { running: [task], meta, brainDir, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
    assert.equal(v.action, 'keep', `${tc.cmd}: must fail-closed to warn without cancel`)
  }
})

test('tracker enforces dual-probe confirmation, clock rollback, log-growth clearing, and native TTY deadlock proof', (t) => {
  const { brainDir, tasksDir } = makeTempBrain(t)
  const logPath = join(tasksDir, 'task-1.log')
  writeFileSync(logPath, '')

  let now = 1_800_000_000_000
  const sessionCwd = realpathSync(brainDir)
  const tracker = createStaleShellTracker({
    policy: 'cancel_stale_shell',
    silenceMs: 600_000,
    zeroByteOnly: true,
    now: () => now,
    inspectProcessTree: (pid) => makeProcTree(pid, [{ pid: 7132, isLeaf: true, ttyStdinBlocked: true, wchan: 'n_tty_read', cpuTicks: 1, cwd: sessionCwd }]),
  })

  const task1 = { id: `${CONV}/task-1`, kind: 'shell', started_at: STARTED, command: 'head -n 55', output_file: logPath }
  const meta1 = new Map([[task1.id, { matchedTool: 'run_command', isDaemon: false, outputFile: logPath }]])

  // Active foreground never triggers
  assert.equal(tracker.evaluate(CONV, { running: [task1], meta: meta1, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: false, probe: true }).action, 'keep')

  // Baseline probe at t=0
  assert.equal(tracker.evaluate(CONV, { running: [task1], meta: meta1, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true }).action, 'keep')

  // Probe 1 at t=600_000ms: captures OS snapshot #1, must NOT trigger yet
  now += 600_000
  assert.equal(tracker.evaluate(CONV, { running: [task1], meta: meta1, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true }).action, 'keep')

  // Clock rollback resets fail-closed
  now -= 1000
  assert.equal(tracker.evaluate(CONV, { running: [task1], meta: meta1, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true }).action, 'keep')

  // Advance full 600_000ms (probe 1 + OS snap #1), then +5_000ms (probe 2 + OS snap #2 with 0 CPU delta) -> cancel_stale_shell!
  now += 600_000
  assert.equal(tracker.evaluate(CONV, { running: [task1], meta: meta1, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true }).action, 'keep')
  now += 5_000
  const p2 = tracker.evaluate(CONV, { running: [task1], meta: meta1, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
  assert.equal(p2.stalled, true)
  assert.equal(p2.action, 'cancel_stale_shell')
  assert.deepEqual(p2.deadlockPids, [7132])
  assert.match(formatStaleShellLog(CONV, p2, true), /path=stale_shell_reap.*pids=\[7132\]/)

  // Log growth immediately clears stalledSince
  writeFileSync(logPath, 'progress\n')
  const futureDate = new Date(now + 10_000)
  utimesSync(logPath, futureDate, futureDate)
  now += 10_000
  const grew = tracker.evaluate(CONV, { running: [task1], meta: meta1, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
  assert.equal(grew.stalled, false)
  assert.equal(grew.stalledChanged, true)
  assert.equal(tracker.stalledSinceOf(CONV), 0)
})

test('session exclusivity gate fails closed for mixed agent/workflow/monitor/daemon/unmatched/active shell AND missing or invalid started_at', (t) => {
  const { brainDir, tasksDir } = makeTempBrain(t)
  const zombieLog = join(tasksDir, 'task-1.log')
  const activeLog = join(tasksDir, 'task-2.log')
  writeFileSync(zombieLog, '')
  writeFileSync(activeLog, 'compiling...\n')

  const zombieTask = { id: `${CONV}/task-1`, kind: 'shell', started_at: STARTED, command: 'head -n 55', output_file: zombieLog }

  const mixedCases = [
    { name: 'coexisting agent task', extra: { id: `${CONV}/task-2`, kind: 'agent', started_at: STARTED }, extraMeta: { matchedTool: 'invoke_subagent', isDaemon: false, outputFile: '' } },
    { name: 'coexisting workflow task', extra: { id: `${CONV}/task-2`, kind: 'workflow', started_at: STARTED }, extraMeta: { matchedTool: 'run_workflow', isDaemon: false, outputFile: '' } },
    { name: 'coexisting monitor/schedule task', extra: { id: `${CONV}/task-2`, kind: 'monitor', started_at: STARTED }, extraMeta: { matchedTool: 'schedule', isDaemon: false, outputFile: '' } },
    { name: 'coexisting daemon run_command', extra: { id: `${CONV}/task-2`, kind: 'shell', started_at: STARTED, command: 'node server.js', output_file: zombieLog }, extraMeta: { matchedTool: 'run_command', isDaemon: true, outputFile: zombieLog } },
    { name: 'coexisting unmatched fallback shell', extra: { id: `${CONV}/task-2`, kind: 'shell', started_at: STARTED, command: 'head -n 55', output_file: zombieLog }, extraMeta: { matchedTool: '', isDaemon: false, outputFile: zombieLog } },
    { name: 'coexisting shell with non-zero log', extra: { id: `${CONV}/task-2`, kind: 'shell', started_at: STARTED, command: 'head -n 55', output_file: activeLog }, extraMeta: { matchedTool: 'run_command', isDaemon: false, outputFile: activeLog } },
    { name: 'coexisting run_command without output_file', extra: { id: `${CONV}/task-2`, kind: 'shell', started_at: STARTED, command: 'head -n 55' }, extraMeta: { matchedTool: 'run_command', isDaemon: false, outputFile: '' } },
    { name: 'coexisting task with missing started_at', extra: { id: `${CONV}/task-2`, kind: 'agent' }, extraMeta: { matchedTool: 'invoke_subagent', isDaemon: false, outputFile: '' } },
    { name: 'coexisting task with invalid started_at', extra: { id: `${CONV}/task-2`, kind: 'shell', started_at: 'not-a-timestamp', command: 'head -n 55', output_file: zombieLog }, extraMeta: { matchedTool: 'run_command', isDaemon: false, outputFile: zombieLog } },
    { name: 'hasUnknownStartTask flag', hasUnknownStartTask: true },
    { name: 'coexisting live invoked subagent', hasLiveSubagent: true },
  ]

  for (const tc of mixedCases) {
    let now = 1_800_000_000_000
    const tracker = createStaleShellTracker({
      policy: 'cancel_stale_shell',
      silenceMs: 600_000,
      now: () => now,
      inspectProcessTree: (pid) => makeProcTree(pid, [{ pid: 7132 }]),
    })
    const running = tc.extra ? [zombieTask, tc.extra] : [zombieTask]
    const meta = new Map([[zombieTask.id, { matchedTool: 'run_command', isDaemon: false, outputFile: zombieLog }]])
    if (tc.extra) meta.set(tc.extra.id, tc.extraMeta)

    tracker.evaluate(CONV, { running, meta, brainDir, acpPid: 5000, acpSessionCount: 1, hasLiveSubagent: !!tc.hasLiveSubagent, hasUnknownStartTask: !!tc.hasUnknownStartTask, foregroundTerminal: true, probe: true })
    now += 600_000
    tracker.evaluate(CONV, { running, meta, brainDir, acpPid: 5000, acpSessionCount: 1, hasLiveSubagent: !!tc.hasLiveSubagent, hasUnknownStartTask: !!tc.hasUnknownStartTask, foregroundTerminal: true, probe: true })
    now += 10_000
    const verdict = tracker.evaluate(CONV, { running, meta, brainDir, acpPid: 5000, acpSessionCount: 1, hasLiveSubagent: !!tc.hasLiveSubagent, hasUnknownStartTask: !!tc.hasUnknownStartTask, foregroundTerminal: true, probe: true })
    assert.equal(verdict.stalled, false, `${tc.name}: must not mark session stalled`)
    assert.equal(verdict.action, 'keep', `${tc.name}: must fail-closed without cancel`)
    assert.equal(tracker.stalledSinceOf(CONV), 0, `${tc.name}: background_stalled_since must stay unset`)
  }
})

test('default warn policy emits rate-limited warning and background_stalled_since without cancelling', (t) => {
  const { brainDir, tasksDir } = makeTempBrain(t)
  const logPath = join(tasksDir, 'task-1.log')
  writeFileSync(logPath, '')

  let now = 1_800_000_000_000
  const tracker = createStaleShellTracker({ now: () => now })
  assert.equal(tracker.config.policy, 'warn')

  const task = { id: `${CONV}/task-1`, kind: 'shell', started_at: STARTED, command: 'head -n 55', output_file: logPath }
  const meta = new Map([[task.id, { matchedTool: 'run_command', isDaemon: false, outputFile: logPath }]])

  tracker.evaluate(CONV, { running: [task], meta, brainDir, foregroundTerminal: true, probe: true })
  now += 600_000
  tracker.evaluate(CONV, { running: [task], meta, brainDir, foregroundTerminal: true, probe: true })
  now += 5_000
  const v1 = tracker.evaluate(CONV, { running: [task], meta, brainDir, foregroundTerminal: true, probe: true })
  assert.equal(v1.stalled, true)
  assert.equal(v1.action, 'keep')
  assert.equal(v1.shouldWarn, true)
  assert.equal(v1.stalledSince, 1_800_000_000_000)

  now += 10_000
  const v2 = tracker.evaluate(CONV, { running: [task], meta, brainDir, foregroundTerminal: true, probe: true })
  assert.equal(v2.stalled, true)
  assert.equal(v2.action, 'keep')
  assert.equal(v2.shouldWarn, false)
})

test('acp.js backgroundWaiting runs bounded periodic probes instead of permanent timer blindness', async () => {
  let state = { alive: true, stalled: false, action: 'keep' }
  let probeCalls = 0
  let pausedFlags = []
  let probeCallbacks = 0
  const writes = []
  const logs = []

  const acp = new AgyAcpClient({
    bin: 'agy',
    promptInactivityMs: 60,
    log: (line) => logs.push(line),
    hasLiveBackground: (_sid, ctx) => {
      probeCalls++
      pausedFlags.push(ctx?.paused)
      return state
    },
    onBackgroundProbe: () => { probeCallbacks++ },
  })
  const stdin = new Writable({ write(chunk, _enc, cb) { writes.push(String(chunk)); cb() } })
  acp.proc = { pid: 4321, stdin, exitCode: 0, signalCode: null }
  const cancels = () => writes.filter(l => l.includes('"method":"session/cancel"')).length

  try {
    let settled = false
    const outcome = acp._rawCall('session/prompt', { sessionId: CONV }, 0)
    outcome.catch(() => {}).finally(() => { settled = true })
    acp.setPromptPaused(CONV, true)

    await delay(160)
    assert.ok(probeCalls >= 2, `expected >= 2 periodic probes while backgroundWaiting, got ${probeCalls}`)
    assert.ok(pausedFlags.every(p => p === true))
    assert.equal(settled, false)
    assert.equal(cancels(), 0)

    state = { alive: true, stalled: true, action: 'keep' }
    await delay(90)
    assert.ok(probeCallbacks >= 1)
    assert.equal(settled, false)
    assert.equal(cancels(), 0)

    state = { alive: false, stalled: false, action: 'end' }
    await assert.rejects(outcome, /prompt inactive for 60ms/)
    assert.equal(cancels(), 0)
  } finally {
    await acp.stop()
  }
})

test('acp.js cancel_stale_shell verdict sends session/cancel with path=stale_shell_reap', async () => {
  let recovered = 0
  const writes = []
  const logs = []
  let fired = false
  const acp = new AgyAcpClient({
    bin: 'agy',
    promptInactivityMs: 50,
    log: (line) => logs.push(line),
    hasLiveBackground: () => {
      if (fired) return { alive: true, stalled: false, action: 'keep' }
      fired = true
      return { alive: true, stalled: true, action: 'cancel_stale_shell', onRecover: () => { recovered++ } }
    },
  })
  const stdin = new Writable({ write(chunk, _enc, cb) { writes.push(String(chunk)); cb() } })
  acp.proc = { pid: 4321, stdin, exitCode: 0, signalCode: null }

  try {
    const p = acp._rawCall('session/prompt', { sessionId: CONV }, 0)
    p.catch(() => {})
    await delay(120)
    assert.equal(recovered, 1)
    assert.equal(writes.filter(l => l.includes('"method":"session/cancel"')).length, 1)
    assert.ok(logs.some(l => l.includes('path=stale_shell_reap')))
  } finally {
    await acp.stop()
  }
})

test('isForegroundReplyTerminal requires PLANNER_RESPONSE DONE with no pending interaction, thought, or running tool', () => {
  const now = 1_900_000_000_000
  const turn = {
    startedAt: now - 60_000,
    lastSessionUpdateAt: now - 10_000,
    activeThoughtStep: null,
    pendingThought: '',
    liveSteps: [],
    exportedBaseMax: 1,
    pendingDetach: false,
  }
  const exported = {
    steps: [
      { step_index: 2, type: 'USER_INPUT', status: 'DONE', content: 'run it' },
      { step_index: 3, type: 'PLANNER_RESPONSE', status: 'DONE', content: 'Done.' },
    ],
  }
  assert.equal(isForegroundReplyTerminal(CONV, turn, exported, { now, graceMs: 5_000 }), true)
  assert.equal(isForegroundReplyTerminal(CONV, turn, exported, { now, graceMs: 5_000, blocked: true }), false)
  assert.equal(isForegroundReplyTerminal(CONV, { ...turn, pendingDetach: true }, exported, { now, graceMs: 5_000 }), false)
  assert.equal(isForegroundReplyTerminal(CONV, { ...turn, activeThoughtStep: { thinking: 'hmm' } }, exported, { now, graceMs: 5_000 }), false)
  assert.equal(isForegroundReplyTerminal(CONV, { ...turn, lastSessionUpdateAt: now - 500 }, exported, { now, graceMs: 5_000 }), false)
  assert.equal(isForegroundReplyTerminal(CONV, turn, { steps: [{ step_index: 3, type: 'PLANNER_RESPONSE', status: 'RUNNING', content: 'Done.' }] }, { now, graceMs: 5_000 }), false)
})

test('sampleLogFile fails closed immediately on a FIFO without blocking the event loop', async (t) => {
  if (process.platform === 'win32') return
  const { execFileSync } = await import('node:child_process')
  const { brainDir, tasksDir } = makeTempBrain(t)
  const fifoPath = join(tasksDir, 'task-9.log')
  execFileSync('mkfifo', [fifoPath])
  const start = Date.now()
  const res = sampleLogFile(fifoPath, brainDir)
  assert.equal(res.ok, false)
  assert.equal(res.exists, false)
  assert.ok(Date.now() - start < 500, 'sampleLogFile must not block on FIFO')
})

test('failed cancel does not invoke onRecover and markRecovered retains stalledSince with bounded retry', async (t) => {
  const { root, brainDir, tasksDir } = makeTempBrain(t)
  const sessionCwd = join(root, 'work')
  mkdirSync(sessionCwd, { recursive: true })
  const logPath = join(tasksDir, 'task-1.log')
  writeFileSync(logPath, '')
  const task = { id: `${CONV}/task-1`, kind: 'shell', started_at: '2026-12-08T00:00:00Z', output_file: logPath, command: 'head -n 55' }
  const meta = new Map([[task.id, { matchedTool: 'run_command', isDaemon: false, outputFile: logPath }]])

  let now = 1_900_000_000_000
  const tracker = createStaleShellTracker({
    policy: 'cancel_stale_shell',
    silenceMs: 60_000,
    warnIntervalMs: 120_000,
    now: () => now,
    inspectProcessTree: (pid) => makeProcTree(pid, [{ pid: 9100, cwd: realpathSync(sessionCwd) }]),
  })
  tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
  now += 65_000
  tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
  now += 10_000
  const v1 = tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
  assert.equal(v1.action, 'cancel_stale_shell')

  // After markCancelAttempt(sent=false), cooldown activates AND stalled warning is NOT suppressed.
  const warnOnFail = tracker.markCancelAttempt(CONV, false)
  assert.equal(warnOnFail, true, 'failed cancel must allow stalled warning log instead of suppressing it')
  assert.ok(tracker.stalledSinceOf(CONV) > 0, 'stalledSince must remain active until session actually exits')
  now += 10_000
  const duringCooldown = tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
  assert.equal(duringCooldown.action, 'keep')
  assert.equal(duringCooldown.stalled, true)

  now += 130_000
  tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
  now += 5_000
  const afterCooldown = tracker.evaluate(CONV, { running: [task], meta, brainDir, sessionCwd, acpPid: 5000, acpSessionCount: 1, foregroundTerminal: true, probe: true })
  assert.equal(afterCooldown.action, 'cancel_stale_shell', 'bounded retry must fire if worker ignored cancel')

  // Verify acp.js passes sent=false to onRecover when cancel fails to write to stdin (notify returns false).
  const recoverResults = []
  const acp = new AgyAcpClient({
    bin: 'agy',
    promptInactivityMs: 50,
    hasLiveBackground: () => ({
      alive: true,
      stalled: true,
      action: 'cancel_stale_shell',
      onRecover: (sent) => { recoverResults.push(sent) },
    }),
  })
  const closedStdin = new Writable({ write(_chunk, _enc, cb) { cb() } })
  closedStdin.end()
  acp.proc = { pid: 4322, stdin: { writable: false }, exitCode: 0, signalCode: null }
  // Use writable stream for initial session/prompt send, then flip stdin unwritable before cancel fires.
  const liveStdin = new Writable({ write(_chunk, _enc, cb) { cb() } })
  acp.proc.stdin = liveStdin
  try {
    const promptP = acp._rawCall('session/prompt', { sessionId: CONV }, 0)
    promptP.catch(() => {})
    acp.proc.stdin = { writable: false }
    await delay(120)
    assert.ok(recoverResults.length >= 1 && recoverResults.every((r) => r === false), `expected onRecover(false) on failed cancel, got ${JSON.stringify(recoverResults)}`)
  } finally {
    await acp.stop()
  }

  // Verify async stdin.write error callback (e.g. EPIPE) ALSO passes sent=false to onRecover.
  const asyncRecoverResults = []
  const acpAsync = new AgyAcpClient({
    bin: 'agy',
    promptInactivityMs: 50,
    hasLiveBackground: () => ({
      alive: true,
      stalled: true,
      action: 'cancel_stale_shell',
      onRecover: (sent) => { asyncRecoverResults.push(sent) },
    }),
  })
  const failingCancelStdin = new Writable({
    write(chunk, _enc, cb) {
      if (String(chunk).includes('"session/cancel"')) {
        setTimeout(() => cb(new Error('write EPIPE')), 5)
        return
      }
      cb()
    },
  })
  failingCancelStdin.on('error', () => {})
  acpAsync.proc = { pid: 4323, stdin: failingCancelStdin, exitCode: 0, signalCode: null }
  try {
    const promptP = acpAsync._rawCall('session/prompt', { sessionId: CONV }, 0)
    promptP.catch(() => {})
    await delay(130)
    assert.ok(asyncRecoverResults.length >= 1 && asyncRecoverResults.every((r) => r === false), `expected onRecover(false) on async EPIPE write error, got ${JSON.stringify(asyncRecoverResults)}`)
  } finally {
    await acpAsync.stop()
  }
})
