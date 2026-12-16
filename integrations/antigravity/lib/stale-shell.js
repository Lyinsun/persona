// Module Charter: stale-shell.js
// - Purpose: Layer 1 read-only task-log stall probing (warn default) and Layer 2 native Linux /proc TTY
//   stdin deadlock proof gating opt-in cancel_stale_shell recovery after a terminal foreground reply.
// - Boundaries: Read-only /proc and O_NOFOLLOW fstatSync on per-sample root-validated task logs; never
//   writes/creates files, never spawns processes, and never issues ACP RPCs directly.
// - Inputs: Running tasks, internal metadata (matchedTool, isDaemon, outputFile), trusted brainDir,
//   sessionCwd, ACP worker pid & session count, foreground-DONE signal, config, and monotonic clock.
// - Outputs: Structured probe verdicts ({ alive, stalled, action, stalledSince, staleShells, ... }) and
//   rate-limited diagnostic log lines.
// - Invariants: Fail-closed on invalid config (<60s or unknown policy), missing logs (ENOENT), parent/leaf
//   symlink or ABA swaps (atomic /proc/self/fd/<fd> verification on Linux), missing/invalid task started_at,
//   shared multi-session ACP workers (acpSessionCount !== 1), unreadable /proc/.../children, leaf cwd outside
//   sessionCwd, non-run_command/daemon/agent/workflow/monitor/unmatched tasks, active foreground/pending asks,
//   non-Linux hosts, non-TTY-read processes, and any subtree CPU or PID activity.
//   Operational premise: only after PLANNER_RESPONSE DONE with zero pending interaction cards in a dedicated
//   single-session ACP worker, a headless background run_command has no interactive terminal able to supply
//   TTY input; combined with cwd attribution, existing 0-byte log, and 0 CPU delta, opt-in cancel is allowed.
//   (unblock_queue is omitted: dropping hub wait without cancel leaves agy session/prompt blocked.)
import { closeSync, constants, fstatSync, lstatSync, openSync, readdirSync, readFileSync, readlinkSync, realpathSync } from "node:fs";
import { basename, join, resolve } from "node:path";

export const DEFAULT_STALE_SHELL_POLICY = "warn";
export const DEFAULT_STALE_SHELL_SILENCE_MS = 600_000;
export const MIN_STALE_SHELL_SILENCE_MS = 60_000;

const VALID_POLICIES = new Set(["warn", "cancel_stale_shell"]);
const TASK_LOG_NAME_RE = /^task-[0-9]+\.log$/;
const TTY_DEV_RE = /^\/dev\/(?:pts\/\d+|tty\S*)$/;
const TTY_WCHANS = new Set(["n_tty_read", "tty_read"]);
const MAX_TREE_NODES = 256;
const SYS_READ = process.arch === "x64" ? 0 : process.arch === "arm64" ? 63 : -1;

export function resolveStaleShellConfig(options = {}, env = process.env) {
  const rawPolicy = options.policy !== undefined ? options.policy : env?.PERSONA_AGY_STALE_SHELL_POLICY;
  const normPolicy = typeof rawPolicy === "string" ? rawPolicy.trim().toLowerCase() : "";
  const policy = VALID_POLICIES.has(normPolicy) ? normPolicy : DEFAULT_STALE_SHELL_POLICY;
  const rawSilence = options.silenceMs !== undefined ? options.silenceMs : env?.PERSONA_AGY_STALE_SHELL_SILENCE_MS;
  const parsedSilence = typeof rawSilence === "number" ? rawSilence : (typeof rawSilence === "string" && rawSilence.trim() !== "" ? Number(rawSilence.trim()) : Number.NaN);
  const silenceMs = Number.isFinite(parsedSilence) && parsedSilence >= MIN_STALE_SHELL_SILENCE_MS ? Math.floor(parsedSilence) : DEFAULT_STALE_SHELL_SILENCE_MS;
  const rawZero = options.zeroByteOnly !== undefined ? options.zeroByteOnly : env?.PERSONA_AGY_STALE_SHELL_ZERO_BYTE_ONLY;
  const zeroByteOnly = typeof rawZero === "boolean" ? rawZero : !(typeof rawZero === "string" && /^(?:false|0|no|off)$/i.test(rawZero.trim()));
  const warnIntervalMs = Number.isFinite(options.warnIntervalMs) && options.warnIntervalMs > 0 ? Math.floor(options.warnIntervalMs) : Math.min(silenceMs, 300_000);
  const pollSampleMs = Number.isFinite(options.pollSampleMs) && options.pollSampleMs > 0 ? Math.floor(options.pollSampleMs) : 5_000;
  return { policy, silenceMs, zeroByteOnly, warnIntervalMs, pollSampleMs };
}

// Verify an already-open fd's kernel-resolved path via /proc/self/fd/<fd> on Linux so parent-directory
// ABA symlink swaps around openSync can never escape trustedBrainDir.
export function verifyOpenedLogFd(fd, realTrustedBrainDir, fileName) {
  if (!Number.isInteger(fd) || fd < 0 || !realTrustedBrainDir || !TASK_LOG_NAME_RE.test(fileName)) return false;
  const canonicalExpected = join(realTrustedBrainDir, ".system_generated", "tasks", fileName);
  try {
    return readlinkSync(`/proc/self/fd/${fd}`) === canonicalExpected;
  } catch {
    return false;
  }
}

// Re-validate every path segment under trustedBrainDir on every sample and read metadata via O_NOFOLLOW fd.
// Missing files (ENOENT) and any symlink/ABA/boundary failure fail closed with { ok: false, exists: false }.
export function sampleLogFile(filePath, trustedBrainDir) {
  if (typeof filePath !== "string" || typeof trustedBrainDir !== "string" || !filePath || !trustedBrainDir) {
    return { ok: false, exists: false };
  }
  const fileName = basename(filePath);
  if (!TASK_LOG_NAME_RE.test(fileName)) return { ok: false, exists: false };
  const base = resolve(trustedBrainDir);
  const sysDir = join(base, ".system_generated");
  const tasksDir = join(sysDir, "tasks");
  const expected = resolve(tasksDir, fileName);
  if (resolve(filePath) !== expected) return { ok: false, exists: false };

  let realBase;
  try {
    realBase = realpathSync(base);
    for (const dir of [sysDir, tasksDir]) {
      const st = lstatSync(dir);
      if (st.isSymbolicLink() || !st.isDirectory()) return { ok: false, exists: false };
    }
    if (realpathSync(tasksDir) !== join(realBase, ".system_generated", "tasks")) return { ok: false, exists: false };
  } catch {
    return { ok: false, exists: false };
  }

  let fd;
  try {
    fd = openSync(expected, constants.O_RDONLY | (constants.O_NOFOLLOW || 0) | (constants.O_NONBLOCK || 0));
    const st = fstatSync(fd);
    if (!st.isFile()) return { ok: false, exists: false };
    if (process.platform === "linux") {
      // Atomic kernel check of the opened struct file's canonical path; immune to parent ABA symlink swaps.
      if (!verifyOpenedLogFd(fd, realBase, fileName)) return { ok: false, exists: false };
    } else {
      // Non-Linux hosts (where Layer 2 cancel_stale_shell also fails closed) retain re-validation around fd.
      if (realpathSync(tasksDir) !== join(realBase, ".system_generated", "tasks")) return { ok: false, exists: false };
      const lst = lstatSync(expected);
      if (lst.isSymbolicLink() || lst.dev !== st.dev || lst.ino !== st.ino) return { ok: false, exists: false };
    }
    return { ok: true, exists: true, size: st.size, mtimeMs: st.mtimeMs };
  } catch {
    return { ok: false, exists: false };
  } finally {
    if (fd !== undefined) {
      try { closeSync(fd); } catch {}
    }
  }
}

export function isTtyStdinBlocked(fd0Target, state, wchan, syscallText, sysReadNo = SYS_READ) {
  if (state !== "S" || typeof fd0Target !== "string" || !TTY_DEV_RE.test(fd0Target)) return false;
  const wc = typeof wchan === "string" ? wchan.trim() : "";
  if (TTY_WCHANS.has(wc)) return true;
  if (wc !== "0" || sysReadNo < 0 || typeof syscallText !== "string") return false;
  const parts = syscallText.trim().split(/\s+/);
  if (parts.length < 2) return false;
  const sysno = Number(parts[0]);
  const fd = Number(parts[1]);
  return Number.isInteger(sysno) && sysno === sysReadNo && Number.isInteger(fd) && fd === 0;
}

function parseProcStat(raw) {
  const rp = raw.lastIndexOf(")");
  if (rp < 0) return null;
  const f = raw.slice(rp + 2).trim().split(/\s+/);
  if (f.length < 20) return null;
  const state = f[0];
  const utime = Number(f[11]);
  const stime = Number(f[12]);
  const startTime = f[19];
  if (!Number.isSafeInteger(utime) || !Number.isSafeInteger(stime) || !startTime) return null;
  return { state, cpuTicks: utime + stime, startTime };
}

export function readDirectChildren(pid, procRoot = "/proc") {
  const kids = [];
  const taskDir = `${procRoot}/${pid}/task`;
  let tids;
  try { tids = readdirSync(taskDir); } catch { return { ok: false, kids: [] }; }
  if (tids.length === 0) return { ok: false, kids: [] };
  for (const tid of tids) {
    let text;
    try { text = readFileSync(`${taskDir}/${tid}/children`, "utf8").trim(); } catch { return { ok: false, kids: [] }; }
    if (!text) continue;
    for (const tok of text.split(/\s+/)) {
      const cpid = Number(tok);
      if (Number.isSafeInteger(cpid) && cpid > 0) kids.push(cpid);
    }
  }
  return { ok: true, kids };
}

export function inspectAcpProcessTree(rootPid, procRoot = "/proc") {
  if ((procRoot === "/proc" && process.platform !== "linux") || !Number.isSafeInteger(rootPid) || rootPid <= 0) {
    return { supported: false };
  }
  const visited = new Set([rootPid]);
  const queue = [rootPid];
  const childrenOf = new Map();
  const nodes = new Map();
  try {
    while (queue.length > 0) {
      const pid = queue.shift();
      const childRes = readDirectChildren(pid, procRoot);
      if (!childRes.ok) return { supported: false };
      childrenOf.set(pid, childRes.kids);
      for (const cpid of childRes.kids) {
        if (visited.has(cpid)) continue;
        visited.add(cpid);
        if (nodes.size >= MAX_TREE_NODES) return { supported: false };
        const stat = parseProcStat(readFileSync(`${procRoot}/${cpid}/stat`, "utf8"));
        if (!stat) return { supported: false };
        let fd0 = "", wchan = "", syscall = "", cwd = "";
        try { fd0 = readlinkSync(`${procRoot}/${cpid}/fd/0`); } catch {}
        try { wchan = readFileSync(`${procRoot}/${cpid}/wchan`, "utf8").trim(); } catch {}
        try { syscall = readFileSync(`${procRoot}/${cpid}/syscall`, "utf8").trim(); } catch {}
        try { cwd = readlinkSync(`${procRoot}/${cpid}/cwd`); } catch {}
        nodes.set(cpid, {
          pid: cpid,
          state: stat.state,
          cpuTicks: stat.cpuTicks,
          startTime: stat.startTime,
          fd0,
          wchan,
          cwd,
          ttyStdinBlocked: isTtyStdinBlocked(fd0, stat.state, wchan, syscall),
          isLeaf: false,
        });
        queue.push(cpid);
      }
    }
  } catch {
    return { supported: false };
  }
  for (const [pid, node] of nodes) {
    node.isLeaf = (childrenOf.get(pid)?.length || 0) === 0;
  }
  return { supported: true, rootPid, nodes };
}

function cwdWithinSession(procCwd, expectedRealCwd) {
  if (typeof procCwd !== "string" || !procCwd || !expectedRealCwd) return false;
  const normProc = procCwd.length > 1 ? procCwd.replace(/\/+$/, "") : procCwd;
  const normExp = expectedRealCwd.length > 1 ? expectedRealCwd.replace(/\/+$/, "") : expectedRealCwd;
  return normProc === normExp || normProc.startsWith(normExp === "/" ? "/" : `${normExp}/`);
}

export function verifyTtyStdinDeadlock(prev, curr, sessionCwd = "") {
  if (typeof sessionCwd !== "string" || !sessionCwd.trim()) {
    return { ok: false, blockedPids: [], reason: "invalid_session_cwd" };
  }
  let realSessionCwd = "";
  try { realSessionCwd = realpathSync(sessionCwd); } catch { return { ok: false, blockedPids: [], reason: "invalid_session_cwd" }; }
  if (!prev?.supported || !curr?.supported || prev.rootPid !== curr.rootPid) return { ok: false, blockedPids: [] };
  if (!(curr.nodes instanceof Map) || !(prev.nodes instanceof Map) || curr.nodes.size === 0 || curr.nodes.size !== prev.nodes.size) {
    return { ok: false, blockedPids: [] };
  }
  const blockedPids = [];
  let leafCount = 0;
  for (const [pid, cur] of curr.nodes) {
    const old = prev.nodes.get(pid);
    if (!old || old.startTime !== cur.startTime) return { ok: false, blockedPids: [] };
    if (cur.state !== "S" || old.state !== "S" || cur.cpuTicks !== old.cpuTicks) return { ok: false, blockedPids: [] };
    if (cur.isLeaf) {
      leafCount++;
      if (!cur.ttyStdinBlocked || !old.ttyStdinBlocked) return { ok: false, blockedPids: [] };
      if (!cwdWithinSession(cur.cwd, realSessionCwd) || !cwdWithinSession(old.cwd, realSessionCwd)) {
        return { ok: false, blockedPids: [] };
      }
      blockedPids.push(pid);
    }
  }
  return leafCount > 0 && blockedPids.length === leafCount ? { ok: true, blockedPids } : { ok: false, blockedPids: [] };
}

export function formatStaleShellLog(sessionId, verdict, recovering = false) {
  const items = (verdict.staleShells || []).map(s => `${s.id}:silent=${Math.floor(s.silentMs / 1000)}s,bytes=${s.logBytes}`).join(",");
  const pids = verdict.deadlockPids?.length ? ` pids=[${verdict.deadlockPids.join(",")}]` : "";
  return recovering
    ? `agy stale-shell recovery (${sessionId}): path=stale_shell_reap tasks=[${items}]${pids} reply_done=true`
    : `agy stale-shell warning (${sessionId}): policy=${verdict.policy} tasks=[${items}] reply_done=true`;
}

export function createStaleShellTracker(options = {}) {
  const config = resolveStaleShellConfig(options, options.env);
  const clock = typeof options.now === "function" ? options.now : Date.now;
  const sample = typeof options.sampleLog === "function" ? options.sampleLog : sampleLogFile;
  const inspectTree = typeof options.inspectProcessTree === "function" ? options.inspectProcessTree : inspectAcpProcessTree;
  const sessions = new Map();
  const clear = sessionId => { const prev = sessions.get(sessionId); sessions.delete(sessionId); return !!(prev && prev.stalledSince > 0); };
  const clearAll = () => { sessions.clear(); };
  const noteActivity = sessionId => clear(sessionId);
  // Record a cancel attempt (whether written or failed) with bounded retry cooldown while keeping
  // stalledSince surfaced until the prompt/shell actually terminates (clear/noteActivity).
  // When sent === false, also reports whether a stalled warning should be logged now so a failed
  // cancel attempt never suppresses stalled warnings.
  const markCancelAttempt = (sessionId, sent = true) => {
    const st = sessions.get(sessionId);
    if (!st) return false;
    const now = clock();
    st.lastCancelAt = now;
    st.procSnap = null;
    if (sent) return false;
    const shouldWarn = st.lastWarnAt === 0 || now - st.lastWarnAt >= config.warnIntervalMs;
    if (shouldWarn) st.lastWarnAt = now;
    return shouldWarn;
  };
  const markRecovered = sessionId => markCancelAttempt(sessionId, true);
  const stalledSinceOf = sessionId => sessions.get(sessionId)?.stalledSince || 0;

  function evaluate(sessionId, { running = [], meta, brainDir = "", sessionCwd = "", acpPid = 0, acpSessionCount = 0, hasLiveSubagent = false, hasUnknownStartTask = false, foregroundTerminal = false, probe = false } = {}) {
    const now = clock();
    let state = sessions.get(sessionId);
    const prevStalled = state?.stalledSince || 0;
    if (running.length === 0 && !hasLiveSubagent) {
      sessions.delete(sessionId);
      return { alive: false, stalled: false, action: "end", stalledSince: 0, staleShells: [], shouldWarn: false, stalledChanged: prevStalled !== 0, policy: config.policy };
    }
    if (!foregroundTerminal) {
      if (state) { state.tasks.clear(); state.stalledSince = 0; state.lastCancelAt = 0; state.procSnap = null; }
      return { alive: true, stalled: false, action: "keep", stalledSince: 0, staleShells: [], shouldWarn: false, stalledChanged: prevStalled !== 0, policy: config.policy };
    }
    const anyUnknownStart = hasUnknownStartTask || running.some(t => !Number.isFinite(Date.parse(t?.started_at)));
    if (anyUnknownStart || hasLiveSubagent) {
      if (state) { state.tasks.clear(); state.stalledSince = 0; state.lastCancelAt = 0; state.procSnap = null; }
      return { alive: true, stalled: false, action: "keep", stalledSince: 0, staleShells: [], shouldWarn: false, stalledChanged: prevStalled !== 0, policy: config.policy };
    }
    if (!probe && state && state.lastPollSampleAt > 0 && now >= state.lastPollSampleAt && now - state.lastPollSampleAt < config.pollSampleMs) {
      return { alive: true, stalled: state.stalledSince > 0, action: "keep", stalledSince: state.stalledSince, staleShells: [], shouldWarn: false, stalledChanged: false, policy: config.policy };
    }
    if (!state) { state = { tasks: new Map(), stalledSince: 0, lastWarnAt: 0, lastCancelAt: 0, lastPollSampleAt: 0, procSnap: null }; sessions.set(sessionId, state); }
    if (!probe) state.lastPollSampleAt = now;
    const liveIds = new Set(running.map(t => t.id));
    for (const id of [...state.tasks.keys()]) if (!liveIds.has(id)) state.tasks.delete(id);

    let allStale = !hasLiveSubagent && !hasUnknownStartTask && running.length > 0, earliest = 0;
    const staleShells = [];
    for (const task of running) {
      const info = meta?.get(task.id);
      const outputFile = info?.outputFile || task.output_file || "";
      const hasValidStart = Number.isFinite(Date.parse(task?.started_at));
      if (!hasValidStart || task.kind !== "shell" || info?.matchedTool !== "run_command" || info?.isDaemon === true || !outputFile) {
        allStale = false; state.tasks.delete(task.id); continue;
      }
      const log = sample(outputFile, brainDir);
      // Fail closed on ENOENT, symlink/ABA swap, or any stat failure: missing logs are never 0-byte zombies.
      if (!log?.ok || !log.exists) { allStale = false; state.tasks.delete(task.id); continue; }
      let rec = state.tasks.get(task.id);
      if (!rec || rec.outputFile !== outputFile || now < rec.lastProbeAt) {
        rec = { outputFile, exists: true, size: log.size, mtimeMs: log.mtimeMs, lastGrowthAt: now, lastProbeAt: now, confirmedProbes: 0, stalledSince: 0 };
        state.tasks.set(task.id, rec);
      } else if (log.size !== rec.size || log.mtimeMs !== rec.mtimeMs) {
        Object.assign(rec, { exists: true, size: log.size, mtimeMs: log.mtimeMs, lastGrowthAt: now, lastProbeAt: now, confirmedProbes: 0, stalledSince: 0 });
      } else {
        const silentMs = now - rec.lastGrowthAt;
        const byteOk = !config.zeroByteOnly || log.size === 0;
        if (silentMs >= config.silenceMs && byteOk) {
          if (now > rec.lastProbeAt) rec.confirmedProbes += 1;
          if (!rec.stalledSince) rec.stalledSince = rec.lastGrowthAt;
        } else { rec.confirmedProbes = 0; rec.stalledSince = 0; }
        rec.lastProbeAt = now;
      }
      const silentMs = now - rec.lastGrowthAt;
      if (silentMs >= config.silenceMs && (!config.zeroByteOnly || rec.size === 0) && rec.confirmedProbes >= 2) {
        staleShells.push({ id: task.id, command: task.command || "", outputFile, silentMs, logBytes: rec.size, confirmedProbes: rec.confirmedProbes });
        if (!earliest || rec.stalledSince < earliest) earliest = rec.stalledSince;
      } else allStale = false;
    }

    const dedicatedWorker = acpSessionCount === 1;
    const cancelCooldownActive = state.lastCancelAt > 0 && now >= state.lastCancelAt && now - state.lastCancelAt < config.warnIntervalMs;
    if (allStale && staleShells.length === running.length && staleShells.length > 0) {
      let canCancel = false, deadlockPids = [];
      if (probe && config.policy === "cancel_stale_shell" && !cancelCooldownActive && dedicatedWorker) {
        const currTree = inspectTree(acpPid);
        if (currTree?.supported) {
          if (state.procSnap && state.procSnap.at < now) {
            const proof = verifyTtyStdinDeadlock(state.procSnap.tree, currTree, sessionCwd);
            if (proof.ok) { canCancel = true; deadlockPids = proof.blockedPids; }
            else state.procSnap = { at: now, tree: currTree };
          } else {
            state.procSnap = { at: now, tree: currTree };
          }
        } else {
          state.procSnap = null;
        }
      } else if (!dedicatedWorker) {
        state.procSnap = null;
      }
      const nextStalled = prevStalled || earliest || now;
      state.stalledSince = nextStalled;
      const shouldWarn = !canCancel && (state.lastWarnAt === 0 || now - state.lastWarnAt >= config.warnIntervalMs);
      if (shouldWarn) state.lastWarnAt = now;
      return { alive: true, stalled: true, action: canCancel ? "cancel_stale_shell" : "keep", stalledSince: nextStalled, staleShells, deadlockPids, shouldWarn, stalledChanged: prevStalled !== nextStalled, policy: config.policy, logged: shouldWarn || canCancel };
    }

    // Capture first OS process-tree snapshot once probe 1 confirms silence on a dedicated single-session worker.
    const readyForSnap = dedicatedWorker && !hasLiveSubagent && !hasUnknownStartTask && running.length > 0 && state.tasks.size === running.length && [...state.tasks.values()].every(r => r.confirmedProbes >= 1);
    if (!readyForSnap) {
      state.procSnap = null;
    } else if (probe && config.policy === "cancel_stale_shell" && !cancelCooldownActive && !state.procSnap) {
      const snap = inspectTree(acpPid);
      state.procSnap = snap?.supported ? { at: now, tree: snap } : null;
    }

    state.stalledSince = 0;
    state.lastCancelAt = 0;
    return { alive: true, stalled: false, action: "keep", stalledSince: 0, staleShells: [], shouldWarn: false, stalledChanged: prevStalled !== 0, policy: config.policy };
  }

  return { config, evaluate, clear, clearAll, noteActivity, markCancelAttempt, markRecovered, stalledSinceOf };
}
