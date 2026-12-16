import assert from 'node:assert/strict'
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { fileURLToPath } from 'node:url'
import { startFakeNode, until } from '../../runtime-sdk/testing/fake-node.js'
import { toPersonaId } from '../lib/map.js'
import { createAgyRuntime } from '../lib/runtime.js'

const FAKE = fileURLToPath(new URL('./fake-acp-stale-shell.mjs', import.meta.url))
const SESSION = '0c7d2c4e-5b1a-4f3e-9a6d-2f8b1c3d4e5f'
const TIMEOUT = 15_000

function isPidAlive(pid) {
  if (!Number.isInteger(pid) || pid <= 0) return false
  try { process.kill(pid, 0); return true } catch { return false }
}

function readRecords(recordFile) {
  return readFileSync(recordFile, 'utf8').split('\n').filter(Boolean).map((line) => JSON.parse(line))
}

async function setupHarness(t, { scenario = 'zombie-only', env = {}, runtimeOpts = {} } = {}) {
  const dir = mkdtempSync(join(tmpdir(), 'agy-stale-e2e-'))
  const recordFile = join(dir, 'record.jsonl')
  const agyDir = join(dir, 'config')
  const agyBin = join(dir, 'agy')
  writeFileSync(recordFile, '')
  mkdirSync(join(agyDir, 'brain', SESSION), { recursive: true })
  writeFileSync(
    agyBin,
    `#!/bin/sh\nexec '${process.execPath}' '${FAKE}' --record '${recordFile}' --session '${SESSION}' --agy-dir '${agyDir}' --scenario '${scenario}' "$@"\n`,
  )
  chmodSync(agyBin, 0o755)

  const logs = []
  let fakeNow = Date.now()
  const n = await startFakeNode(t)
  n.resolve = () => new Promise(() => {})

  const runtime = createAgyRuntime({
    agyBin,
    agyDir,
    home: dir,
    socketPath: n.path,
    env: { ...process.env, ...env },
    log: (line) => logs.push(line),
    promptInactivityMs: 120,
    exportPollMs: 60,
    bgWaitGraceMs: 1_000,
    now: () => fakeNow,
    ...runtimeOpts,
  })

  t.after(async () => {
    try { await runtime.stop() } catch {}
    for (const ev of readRecords(recordFile)) {
      for (const pid of [ev.spawnedChild, ev.helperPid, ev.started]) {
        if (isPidAlive(pid)) {
          try { process.kill(pid, 'SIGKILL') } catch {}
        }
      }
    }
    rmSync(dir, { recursive: true, force: true })
  })

  runtime.start()
  await n.ready

  const rowOf = (pid) => n.last('runtime.sessions')?.sessions.find((s) => s.session_id === pid)
  return {
    dir,
    agyDir,
    recordFile,
    logs,
    n,
    runtime,
    rowOf,
    advanceNow: (ms) => { fakeNow += ms },
  }
}

test('Scenario A (default warn): detects 0-byte PTY head -n 55, surfaces background_stalled_since and rate-limited warning without killing child, clears on log growth', async (t) => {
  const h = await setupHarness(t, { scenario: 'zombie-only' })
  const { session } = await h.n.peer.call('session.start', { cwd: h.dir, prompt: 'turn 1', assistant: true })
  const pid = session.session_id
  assert.equal(pid, toPersonaId(SESSION))

  await until('PTY head child spawned', () => readRecords(h.recordFile).some((r) => r.spawnedChild > 0), TIMEOUT)
  const childPid = readRecords(h.recordFile).find((r) => r.spawnedChild > 0).spawnedChild
  assert.equal(isPidAlive(childPid), true, 'real PTY head -n 55 child must be alive')

  const queuedRes = await h.n.peer.call('session.send', { session_id: pid, text: 'follow-up 2', assistant: true })
  assert.equal(queuedRes.queued, true)

  h.advanceNow(2_000)
  await delay(180)
  h.advanceNow(605_000)
  await delay(180)
  h.advanceNow(10_000)
  await until('background_stalled_since surfaced', () => Boolean(h.rowOf(pid)?.background_stalled_since), TIMEOUT)

  const row = h.rowOf(pid)
  assert.ok(row.background_stalled_since)
  assert.equal(row.background?.length, 1)
  assert.equal(row.background[0].id, `${SESSION}/task-7132`)
  assert.ok(h.logs.some((l) => l.includes('agy stale-shell warning') && l.includes('task-7132') && l.includes('bytes=0')))

  await delay(260)
  assert.equal(readRecords(h.recordFile).filter((r) => r.method === 'session/cancel').length, 0)
  assert.equal(isPidAlive(childPid), true, 'warn policy must not kill child process')
  assert.equal(h.logs.filter((l) => l.includes('agy stale-shell warning')).length, 1)

  const logPath = join(h.agyDir, 'brain', SESSION, '.system_generated', 'tasks', 'task-7132.log')
  writeFileSync(logPath, 'new output line\n')
  h.advanceNow(10_000)
  await until('background_stalled_since cleared on log growth', () => h.rowOf(pid)?.background_stalled_since === undefined, TIMEOUT)
})

test('Scenario B (cancel_stale_shell + mixed healthy agent, active shell, or missing started_at): exclusivity gate fails closed without killing', async (t) => {
  for (const scenario of ['mixed-agent', 'mixed-active-shell', 'unknown-start-mixed']) {
    await t.test(scenario, async (st) => {
      const h = await setupHarness(st, {
        scenario,
        env: { PERSONA_AGY_STALE_SHELL_POLICY: 'cancel_stale_shell' },
      })
      const { session } = await h.n.peer.call('session.start', { cwd: h.dir, prompt: 'turn 1', assistant: true })
      const pid = session.session_id

      await until('PTY head child spawned', () => readRecords(h.recordFile).some((r) => r.spawnedChild > 0), TIMEOUT)
      const childPid = readRecords(h.recordFile).find((r) => r.spawnedChild > 0).spawnedChild

      h.advanceNow(2_000)
      await delay(180)
      h.advanceNow(610_000)
      await delay(180)
      h.advanceNow(10_000)
      await delay(260)

      assert.equal(readRecords(h.recordFile).filter((r) => r.method === 'session/cancel').length, 0, `${scenario}: must never send session/cancel`)
      assert.equal(h.rowOf(pid)?.background_stalled_since, undefined, `${scenario}: must not mark session stalled`)
      assert.equal(isPidAlive(childPid), true, `${scenario}: must not kill processes`)
    })
  }
})

test('Scenario C (cancel_stale_shell negative immunity): silent 0-byte sleep/node/python3 jobs, ENOENT missing logs, wrong-cwd PTY, and sole unknown-start task never cancel or drop wait', async (t) => {
  for (const scenario of ['silent-sleep', 'silent-node', 'silent-python', 'missing-log', 'wrong-cwd-pty', 'sole-unknown-start']) {
    await t.test(scenario, async (st) => {
      const h = await setupHarness(st, {
        scenario,
        env: { PERSONA_AGY_STALE_SHELL_POLICY: 'cancel_stale_shell' },
      })
      const { session } = await h.n.peer.call('session.start', { cwd: h.dir, prompt: 'turn 1', assistant: true })
      const pid = session.session_id

      await until('background child spawned', () => readRecords(h.recordFile).some((r) => r.spawnedChild > 0), TIMEOUT)
      const childPid = readRecords(h.recordFile).find((r) => r.spawnedChild > 0).spawnedChild

      // Advance across 3 probe windows past 600s
      h.advanceNow(2_000)
      await delay(180)
      h.advanceNow(610_000)
      await delay(180)
      h.advanceNow(15_000)
      await delay(180)
      h.advanceNow(15_000)
      await delay(220)

      assert.equal(readRecords(h.recordFile).filter((r) => r.method === 'session/cancel').length, 0, `${scenario}: must fail-closed to warn without session/cancel`)
      assert.equal(isPidAlive(childPid), true, `${scenario}: child must remain alive`)
      assert.equal(h.runtime.idle(), false, `${scenario}: turn must remain alive (never prematurely ended as promptInactive)`)
      if (scenario === 'missing-log' || scenario === 'sole-unknown-start') {
        assert.equal(h.rowOf(pid)?.background_stalled_since, undefined, `${scenario}: must never set background_stalled_since`)
      }
    })
  }
})

test('Scenario D (cancel_stale_shell positive): real PTY head -n 55 proven deadlocked via Linux /proc triggers safe recovery and delivers queued message 2', async (t) => {
  if (process.platform !== 'linux') {
    t.skip('Linux /proc native TTY deadlock proof test requires Linux')
    return
  }
  const h = await setupHarness(t, {
    scenario: 'zombie-only',
    env: { PERSONA_AGY_STALE_SHELL_POLICY: 'cancel_stale_shell' },
  })
  const { session } = await h.n.peer.call('session.start', { cwd: h.dir, prompt: 'turn 1', assistant: true })
  const pid = session.session_id

  await until('PTY head child spawned', () => readRecords(h.recordFile).some((r) => r.spawnedChild > 0), TIMEOUT)
  const childPid = readRecords(h.recordFile).find((r) => r.spawnedChild > 0).spawnedChild
  assert.equal(isPidAlive(childPid), true)

  // Allow head -n 55 a moment to enter blocking read(0) on /dev/pts/* before probing
  await delay(150)

  const queuedRes = await h.n.peer.call('session.send', { session_id: pid, text: 'deliver queued message 2', assistant: true })
  assert.equal(queuedRes.queued, true)
  await until('message 2 visible in queue', () => h.rowOf(pid)?.queued?.length === 1, TIMEOUT)

  // Baseline probe after foreground reply finishes
  h.advanceNow(2_000)
  await delay(180)

  // Probe 1 past 600_000ms: captures OS /proc snapshot #1, must NOT cancel yet
  h.advanceNow(605_000)
  await delay(180)
  assert.equal(readRecords(h.recordFile).filter((r) => r.method === 'session/cancel').length, 0, 'single probe must not trigger cancel')

  // Probe 2 monotonically past 600_000ms: OS /proc snapshot #2 confirms 0 CPU delta + TTY read(0) deadlock -> recovers!
  h.advanceNow(10_000)
  await until('queued message 2 sent to agy acp', () => {
    return readRecords(h.recordFile).filter((r) => r.method === 'session/prompt').length >= 2
  }, TIMEOUT)

  const records = readRecords(h.recordFile)
  assert.equal(records.filter((r) => r.method === 'session/cancel').length, 1)
  assert.ok(h.logs.some((l) => l.includes('path=stale_shell_reap') && l.includes('task-7132') && l.includes(`pids=[${childPid}]`)))
  await until('PTY head child exited', () => !isPidAlive(childPid), TIMEOUT)
  await until('runtime becomes idle after turn 2', () => h.runtime.idle(), TIMEOUT)
  await until('queuedTurns drained in runtime.sessions', () => h.rowOf(pid)?.queued === undefined && h.rowOf(pid)?.background_stalled_since === undefined, TIMEOUT)
  const secondPrompt = records.filter((r) => r.method === 'session/prompt')[1]
  assert.equal(secondPrompt.params.prompt.find((b) => b.type === 'text')?.text, 'deliver queued message 2')
})
