import { isAuthenticationRequired, nativeAuthError } from "./errors.js";
import { NativeOAuthRecovery, isNativeOAuthChannel } from "./pool.js";
import { fileSignInEnv } from "./sign-in.js";
import{RpcError}from"../../runtime-sdk/index.js";
import{assistantSearchPaths}from"./compat.js";import{nativeMethodMissing,nativePortOf}from"./probe.js";import{spawn}from"node:child_process";import{EventEmitter}from"node:events";import{createInterface}from"node:readline";import{closeSync,constants,existsSync,fstatSync,lstatSync,mkdirSync,mkdtempSync,openSync,readdirSync,readFileSync,readSync,realpathSync,rmSync,statSync,writeFileSync}from"node:fs";import{tmpdir}from"node:os";import{join,dirname,delimiter,isAbsolute,sep}from"node:path";import{request}from"node:http";const launchPath=(value,cwd)=>value.split(delimiter).map(entry=>isAbsolute(entry)?entry:cwd+sep+entry).join(delimiter),sessionPath=(value,cwd)=>value&&!isAbsolute(value)?cwd+sep+value:value,MCP_PRELOAD_TIMEOUT_MARKER="Failed to preload the session's MCP servers",DEFAULT_MCP_PRELOAD_RETRY_LIMIT=2,DEFAULT_MCP_PRELOAD_RECOVERY_BUDGET_MS=15e3,INBOX_ATTESTED_METHODS=new Set(["session/resume","session/load","session/prompt","session/set_model","session/set_mode","session/set_config_option"]),abortError=signal=>signal?.reason instanceof Error?signal.reason:new RpcError("request cancelled","cancelled",{delivered:"none"}),awaitSignal=(promise,signal)=>{if(!signal)return promise;if(signal.aborted)return Promise.reject(abortError(signal));let onAbort;const aborted=new Promise((_,reject)=>{onAbort=()=>reject(abortError(signal));signal.addEventListener("abort",onAbort,{once:!0})});return Promise.race([promise,aborted]).finally(()=>signal.removeEventListener("abort",onAbort))},formatKillReason=reason=>{const raw=reason instanceof Error?reason.message:typeof reason=="string"?reason:"",clean=raw.replace(/[\r\n]+/g," ").trim();return clean?clean.length>120?`${clean.slice(0,117)}...`:clean:"unknown"};class AgyAcpClient extends EventEmitter{constructor(options={}){super(),this.beforeStart=options.beforeStart,this.onStartError=options.onStartError,this.startAbort=new AbortController,this.startFlight=null,this.startFlightState=null,this.startFlights=new Set,this.bin=options.bin||"agy",/[/\\]/.test(this.bin)&&!isAbsolute(this.bin)&&(this.bin=process.cwd()+sep+this.bin),this.proxy=options.proxy,this.env={...options.env||{}},this.unsetEnv=Array.isArray(options.unsetEnv)?[...options.unsetEnv]:[],this.authMethod=options.authMethod||"",this.channelSpec=options.channelSpec,this.authRecovery=options.authRecovery||new NativeOAuthRecovery,this.authMethods=[],this.promptAttempts=new Set,this.args=options.args||["acp"],this.log=options.log||(()=>{}),this.onPermissionRequest=options.onPermissionRequest||null,this.onElicitationRequest=options.onElicitationRequest||null,this.inbox=options.inbox===!0,this.guest=options.guest===!0,this.attestedProc=null,this.attestedPid=0,this.proc=null,this.startedAt=0,this.ready=!1,this.readyPromise=null,this.nextId=1,this.pending=new Map,this.late=new Map,this.permissionRequests=0,this.loadedSessions=new Map,this.opSeq=0,this.sessionInFlight=new Map,this.newSessionInFlight=0,this.sessionEvictedAt=new Map,this.availableModels=null,this.agentVersion="",this.supportsAdditionalDirectories=!1,this.closed=!1,this.closeError=null,this.initTimeoutMs=options.initTimeoutMs??6e4,this.promptInactivityMs=options.promptInactivityMs??promptInactivityFromEnv(),this.mcpPreloadRetryLimit=Number.isInteger(options.mcpPreloadRetryLimit)&&options.mcpPreloadRetryLimit>=0?options.mcpPreloadRetryLimit:DEFAULT_MCP_PRELOAD_RETRY_LIMIT,this.mcpPreloadRecoveryBudgetMs=Number.isFinite(options.mcpPreloadRecoveryBudgetMs)&&options.mcpPreloadRecoveryBudgetMs>=0?Math.floor(options.mcpPreloadRecoveryBudgetMs):DEFAULT_MCP_PRELOAD_RECOVERY_BUDGET_MS,this.hasLiveBackground=options.hasLiveBackground||null,this.onBackgroundProbe=options.onBackgroundProbe||null,this.killGraceMs=options.killGraceMs??3e3,this.dying=new Set,this.killReasons=new WeakMap,this.nativeLogs=new Map,this.launchCwd=process.cwd()}async ensureStarted(timeoutMs = 0, callerSignalOrOpts = null) {
  const signal=callerSignalOrOpts&&typeof callerSignalOrOpts==="object"&&"aborted"in callerSignalOrOpts?callerSignalOrOpts:callerSignalOrOpts?.signal??null;
  if(signal?.aborted)throw abortError(signal);
  if(this.proxy&&!this.closed)await awaitSignal(this._checkProxy(),signal);
  if(signal?.aborted)throw abortError(signal);
  if(this.closed)throw this.closeError||stoppedError();
  const makeTimeoutError=()=>{
    const stage=this.startStage;
    const msg=`agy acp startup timed out after ${timeoutMs}ms`;
    if(stage==="pool_admission")return Object.assign(new RpcError(msg,"agy_pool_full",{delivered:"none",retryable:true}),{acpTimeout:true});
    if(stage==="cold_start")return Object.assign(new RpcError(msg,"agy_cold_start_timeout",{delivered:"none",retryable:true}),{acpTimeout:true});
    return Object.assign(new Error(msg),{acpTimeout:true});
  };
  const waitExisting=promise=>{
    if(!(timeoutMs>0)&&!signal)return promise;
    let timer,onAbort;
    const cancel=new Promise((_,reject)=>{
      if(signal){
        onAbort=()=>reject(abortError(signal));
        if(signal.aborted)return onAbort();
        signal.addEventListener("abort",onAbort,{once:true});
      }
      if(timeoutMs>0){
        timer=setTimeout(()=>reject(makeTimeoutError()),timeoutMs);
        timer.unref?.();
      }
    });
    return Promise.race([promise,cancel]).finally(()=>{clearTimeout(timer);if(onAbort)signal?.removeEventListener("abort",onAbort);});
  };
  const joinFlight=(state,existingCaller)=>{
    const caller=existingCaller||{};
    if(!existingCaller)state.callers.add(caller);
    let left=false,timer,onAbort,rejectWait;
    const leave=reason=>{
      if(left)return;
      left=true;
      clearTimeout(timer);
      if(onAbort)signal?.removeEventListener("abort",onAbort);
      state.callers.delete(caller);
      if(reason&&state.callers.size===0&&!state.startupAbort.signal.aborted){
        if(this.startFlightState===state)this.startFlightState=null;
        state.startupAbort.abort(reason);
      }
    };
    const waitPromise=new Promise((_,reject)=>{rejectWait=reject;});
    if(signal){
      onAbort=()=>{
        const err=abortError(signal);
        leave(err);
        rejectWait(err);
      };
      if(signal.aborted){onAbort();return waitPromise;}
      signal.addEventListener("abort",onAbort,{once:true});
    }
    if(timeoutMs>0){
      timer=setTimeout(()=>{
        const err=makeTimeoutError();
        leave(err);
        rejectWait(err);
      },timeoutMs);
      timer.unref?.();
    }
    return Promise.race([state.flight,waitPromise]).finally(()=>leave());
  };
  if(this.startFlightState&&!this.startFlightState.startupAbort.signal.aborted)return joinFlight(this.startFlightState);
  if(this.proc&&this.readyPromise&&this.startFlights.size===0)return waitExisting(this.readyPromise);
  const prevFlights=[...this.startFlights];
  const startupAbort=new AbortController;
  const stopped=()=>startupAbort.abort(this.startAbort.signal.reason);
  if(this.startAbort.signal.aborted)stopped();
  else this.startAbort.signal.addEventListener("abort",stopped,{once:true});
  const caller={};
  const state={startupAbort,callers:new Set([caller]),flight:null};
  const flight=(async()=>{
    try {
      if(prevFlights.length)await awaitSignal(Promise.all(prevFlights.map(p=>p.catch(()=>{}))),startupAbort.signal);
      if(this.closed)throw this.closeError||stoppedError();
      if(startupAbort.signal.aborted)throw abortError(startupAbort.signal);
      if(this.proc&&this.readyPromise)return await awaitSignal(this.readyPromise,startupAbort.signal);
      if(this.beforeStart)await this.beforeStart(startupAbort.signal);
      if(this.closed)throw this.closeError||stoppedError();
      if(startupAbort.signal.aborted)throw abortError(startupAbort.signal);
      return await (this.readyPromise=this._start(startupAbort.signal));
    } catch (error) {
      // All callers share this flight; release a failed start's pool reservation exactly once.
      this.onStartError?.(error);
      throw error;
    }
  })();
  state.flight=flight;
  this.startFlights.add(flight);
  this.startFlight=flight;
  this.startFlightState=state;
  const cleanup=()=>{
    this.startAbort.signal.removeEventListener("abort",stopped);
    this.startFlights.delete(flight);
    this.startFlight=[...this.startFlights].at(-1)||null;
    if(this.startFlightState===state)this.startFlightState=null;
  };
  flight.then(cleanup,cleanup);
  return joinFlight(state,caller);
}

_childEnv(){const parent=this.launchCwd,env={...process.env};for(const k of this.unsetEnv)delete env[k];Object.assign(env,this.env,{PATH:launchPath(this.env.PATH??`${assistantSearchPaths(process.env.HOME||"/root").join(delimiter)}${delimiter}${process.env.PATH||""}`,parent)});env.ANTIGRAVITY_CLI_CONFIG_DIR&&!isAbsolute(env.ANTIGRAVITY_CLI_CONFIG_DIR)&&(env.ANTIGRAVITY_CLI_CONFIG_DIR=parent+sep+env.ANTIGRAVITY_CLI_CONFIG_DIR);return Object.assign(env,fileSignInEnv(env))}
// `agy usage --json` with this worker's env and proxy, from a private dir; its process group dies with it.
async usageCli({timeoutMs=15e3,signal}={}){if(signal?.aborted)throw abortError(signal);if(this.proxy)await awaitSignal(this._checkProxy(),signal);if(signal?.aborted)throw abortError(signal);const args=["usage","--json"],env=this._childEnv(),launch=this.proxy?this.proxy.command(this.bin,args,env):{bin:this.bin,args,env},dir=mkdtempSync(join(tmpdir(),"persona-usage-agy-")),group=process.platform!=="win32";try{return await new Promise((resolve,reject)=>{let child,reason,settled=!1;const out=[[],[]],size=[0,0],killGroup=()=>{try{group?process.kill(-child.pid,"SIGKILL"):child.kill("SIGKILL")}catch{}},stop=why=>{reason??=why,killGroup()},onAbort=()=>stop(abortError(signal)),settle=code=>{settled||(settled=!0,clearTimeout(timer),signal?.removeEventListener("abort",onAbort),reason?reject(reason):resolve({code,stdout:Buffer.concat(out[0]).toString("utf8"),stderr:Buffer.concat(out[1]).toString("utf8")}))},timer=setTimeout(()=>stop(new Error(`agy usage --json timed out after ${timeoutMs}ms`)),timeoutMs);try{child=spawn(launch.bin,launch.args,{cwd:dir,env:launch.env,stdio:["ignore","pipe","pipe"],detached:group,windowsHide:!0})}catch(error){reason=error,settle(null);return}[child.stdout,child.stderr].forEach((stream,i)=>stream.on("data",chunk=>{size[i]<1<<20&&(out[i].push(chunk),size[i]+=chunk.length)})),child.once("exit",()=>{group&&child.pid&&killGroup()}),child.once("error",error=>{reason??=error,child.pid||settle(null)}),child.once("close",settle),signal?.aborted?onAbort():signal?.addEventListener("abort",onAbort,{once:!0})})}finally{rmSync(dir,{recursive:!0,force:!0})}}
async _start(startupSignal) {
  if (startupSignal?.aborted) throw abortError(startupSignal);
  // A failed or aborted start can clear this.proc before the old process exits.
  while (this.dying.size) {
    await awaitSignal(Promise.all([...this.dying]), startupSignal);
    if (this.closed) throw this.closeError || stoppedError();
    if (startupSignal?.aborted) throw abortError(startupSignal);
  }
  const parent = this.launchCwd, childEnv = this._childEnv();

  const directory = mkdtempSync(join(tmpdir(), LAUNCH_PREFIX));
  const launchDirectory = isAbsolute(directory) ? directory : parent + sep + directory;
  const nativeLog = join(launchDirectory, "native.log");
  const paths = { directory: launchDirectory, file: nativeLog };
  trackLaunchDir(paths);
  let child, startedAt = 0;
  try {
    writeFileSync(nativeLog, "", { mode: 0o600 });
    writeOwnerFile(launchDirectory, process.pid);
    const args = [...this.args, "--log-file", nativeLog];
    const launch = this.proxy ? this.proxy.command(this.bin, args, childEnv) : { bin: this.bin, args, env: childEnv };
    paths.workspace = reserveAssistantCwd(launchDirectory, this.assistantCwd);
    startedAt = Date.now();
    child = spawn(launch.bin, launch.args, {
      cwd: paths.workspace?.path ?? launchDirectory, stdio: ["pipe", "pipe", "pipe"], env: launch.env, windowsHide: true,
    });
  } catch (error) {
    this._removeLaunchPaths(paths);
    untrackLaunchDir(paths);
    throw error;
  }
  trackLaunchDir(paths, child);
  if (child.pid) {
    try { writeOwnerFile(launchDirectory, process.pid, child.pid); } catch {}
  }
  this.proc=child,this.startedAt=startedAt,this.nativeLogs.set(child,paths),this.loadedSessions.clear(),child.on("error",err=>{this.log(`agy acp process error: ${err.message}`),this._forget(child,err),(!child.pid||child.exitCode!==null||child.signalCode!==null)&&this._removeNativeLog(child)}),createInterface({input:child.stdout,crlfDelay:1/0}).on("line",line=>{const trimmed=line.trim();if(!trimmed)return;let msg;try{msg=JSON.parse(trimmed)}catch{return}this._onMessage(msg,child)}),child.stderr.on("data",chunk=>{if(this.oauthAuthChildren?.has(child))return;const s=String(chunk).trim();s&&this.log(`agy acp stderr: ${s}`)}),child.stdin.on("error",err=>{this.log(`agy acp stdin error: ${err.message}`),this._forget(child,err)&&this._kill(child,"error")}),child.on("exit",(code,sig)=>{const reason=this.killReasons.get(child)||(code===0&&!sig?"normal":"unexpected");this.log(`agy acp exited (code=${code}, sig=${sig}, reason=${reason})`),this._forget(child,new Error(`agy acp exited (${code??sig})`)),this._removeNativeLog(child)}),child.on("close",()=>{this._removeNativeLog(child)}),child.pid&&this.emit("process",child.pid);const stale=()=>{if(this.closed)throw this.closeError||stoppedError();if(startupSignal?.aborted)throw abortError(startupSignal);if(this.proc!==child)throw new Error("agy acp process changed during startup")};let init;try{init=await this._rawCall("initialize",{protocolVersion:1,clientCapabilities:this.onElicitationRequest?{elicitation:{form:{},url:{}}}:{},clientInfo:{name:"persona",version:"0.1.0"}},this.initTimeoutMs,startupSignal);stale();this.authMethods=Array.isArray(init?.authMethods)?init.authMethods.filter(m=>typeof m?.id==="string").map(m=>({id:m.id})):[];if(this.authMethod&&Array.isArray(init?.authMethods)&&init.authMethods.some(m=>m?.id===this.authMethod))await this._rawCall("authenticate",{methodId:this.authMethod},this.initTimeoutMs,startupSignal);stale()}catch(err){throw this._forget(child,err)&&this._kill(child,startupSignal?.aborted?"start_aborted":"error"),err}return this.agentVersion=init?.agentInfo?.version||"",this.supportsAdditionalDirectories=!!(init?.agentCapabilities?.sessionCapabilities?.additionalDirectories||init?.agentCapabilities?.session_capabilities?.additionalDirectories),this.ready=!0,init}_assertInboxAttested(){if(!this.inbox&&!this.guest)return;if(!this.proc||!this.proc.pid||this.proc!==this.attestedProc||this.proc.pid!==this.attestedPid)throw new RpcError(this.guest?"Guest worker must be attested before loading or resuming a session":"Inbox worker must be attested before loading or resuming a session",this.guest?"guest_policy_error":"inbox_policy_error")}_forget(child,err){if(this.proc!==child)return!1;this.proc=null,this.startedAt=0,this.ready=!1,this.readyPromise=null,this.attestedProc=null,this.attestedPid=0,this.loadedSessions.clear(),this.availableModels=null,this.authMethods=[],this.agentVersion="",this.supportsAdditionalDirectories=!1;const pending=[...this.pending.values()];this.pending.clear();this.late.clear();for(const p of pending)p.reject(err);return this.emit("process",0),!0}_kill(child,reason="unknown"){child&&!this.killReasons.has(child)&&this.killReasons.set(child,formatKillReason(reason));try{child.stdin?.end()}catch{}if(!child.pid||child.exitCode!==null||child.signalCode!==null)return Promise.resolve();const gone=new Promise(resolve=>{const timer=setTimeout(()=>{if(!(child.exitCode!==null||child.signalCode!==null)){const why=this.killReasons.get(child)||"unknown";this.log(`agy acp did not exit ${this.killGraceMs}ms after SIGTERM (reason=${why}), killing it`);try{child.kill("SIGKILL")}catch{}}},this.killGraceMs);timer.unref?.(),child.once("exit",()=>{clearTimeout(timer),resolve()});try{child.kill("SIGTERM")}catch{}});return this.dying.add(gone),gone.then(()=>{this.dying.delete(gone),this.emit("dyingSettled")}),gone}_send(obj){if(this.closed)throw this.closeError||stoppedError();if(!this.proc||!this.proc.stdin.writable)throw new Error("agy acp process is not writable");this.proc.stdin.write(`${JSON.stringify(obj)}
`)}_reply(child,obj){try{if(child&&child===this.proc&&child.stdin.writable){child.stdin.write(`${JSON.stringify(obj)}
`);return}this.log(`agy acp: dropped the answer to request ${obj.id}, the agy process that asked is gone`)}catch(err){this.log(`agy acp: could not answer request ${obj.id}: ${err?.message||err}`)}}_checkProxy(){return this._proxyFlight??=Promise.resolve().then(()=>this.proxy.check()).finally(()=>{this._proxyFlight=null})}_rawCall(method,params,timeoutMs=6e4,signal,late,onSent){if(signal?.aborted)return Promise.reject(abortError(signal));const id=this.nextId++;return new Promise((resolve,reject)=>{const inactivityMs=method==="session/prompt"&&timeoutMs===0?this.promptInactivityMs:0;let timer=timeoutMs>0?setTimeout(()=>{cleanup(),this.pending.delete(id),late&&this.late.set(id,late),reject(Object.assign(new Error(`agy acp ${method} timed out after ${timeoutMs}ms`),{acpTimeout:true}))},timeoutMs):null,permissions=0,backgroundWaiting=!1,onAbort;const cleanup=()=>{clearTimeout(timer),onAbort&&signal?.removeEventListener("abort",onAbort)};if(signal){onAbort=()=>{cleanup(),this.pending.delete(id),reject(abortError(signal))};if(signal.aborted)return onAbort();signal.addEventListener("abort",onAbort,{once:!0})}const normalizeBackground=raw=>{if(raw===!0)return{alive:!0,stalled:!1,action:"keep"};if(!raw||typeof raw!="object")return{alive:!1,stalled:!1,action:"end"};const alive=raw.alive===!0||raw.live===!0,stalled=alive&&raw.stalled===!0,action=typeof raw.action=="string"?raw.action:alive?"keep":"end";return{...raw,alive,stalled,action}},activity=(permissionDelta=0)=>{clearTimeout(timer),permissions+=permissionDelta,!(permissions>0||!this.pending.has(id))&&(timer=setTimeout(()=>{if(backgroundWaiting){if(!this.hasLiveBackground){activity();return}let verdict;try{verdict=normalizeBackground(this.hasLiveBackground(params.sessionId,{paused:!0,inactivityMs}))}catch{verdict={alive:!0,stalled:!1,action:"keep"}}if(!verdict.alive){backgroundWaiting=!1,activity();return}if(verdict.stalled){try{this.onBackgroundProbe?.(params.sessionId,verdict)}catch{}verdict.action==="cancel_stale_shell"&&Promise.resolve(this.cancel(params.sessionId,"stale_shell_reap")).then(sent=>{verdict.onRecover?.(sent!==!1)}).catch(()=>{verdict.onRecover?.(!1)})}activity();return}let verdict;try{verdict=normalizeBackground(this.hasLiveBackground?.(params.sessionId,{paused:!1,inactivityMs}))}catch{verdict={alive:!1,stalled:!1,action:"end"}}if(verdict.alive){if(verdict.stalled){try{this.onBackgroundProbe?.(params.sessionId,verdict)}catch{}verdict.action==="cancel_stale_shell"?Promise.resolve(this.cancel(params.sessionId,"stale_shell_reap")).then(sent=>{verdict.onRecover?.(sent!==!1)}).catch(()=>{verdict.onRecover?.(!1)}):verdict.logged||this.log(`agy acp: prompt idle for ${inactivityMs}ms with stalled background shell (${params.sessionId})`)}else this.log(`agy acp: prompt idle for ${inactivityMs}ms but the session has live background work or a new report, keeping the wait (${params.sessionId})`);activity();return}cleanup(),this.pending.delete(id),this.log(`agy acp: prompt inactive for ${inactivityMs}ms, ending the hub-side wait without session/cancel (${params.sessionId})`),reject(Object.assign(new Error(`Antigravity prompt inactive for ${inactivityMs}ms`),{promptInactive:!0}))},inactivityMs))};this.pending.set(id,{resolve:res=>{cleanup(),resolve(res)},reject:err=>{cleanup(),reject(err)},...inactivityMs>0?{sessionId:params.sessionId,activity,setBackgroundWaiting:paused=>{backgroundWaiting=!!paused,activity()}}:{}}),inactivityMs>0&&activity();try{this._send({jsonrpc:"2.0",id,method,params})}catch(err){cleanup(),this.pending.delete(id),reject(err);return}onSent?.()})}notify(method,params,path=""){if(method==="session/cancel"){this.log(`agy acp: sending session/cancel for ${params?.sessionId} (path=${path||"unspecified"})`);for(const attempt of this.promptAttempts)attempt.sessionId===params?.sessionId&&(attempt.cancelled=true)}if(!this.proc||!this.proc.stdin.writable)return!1;try{return this._send({jsonrpc:"2.0",method,params}),!0}catch(err){return this.log(`agy acp: could not send ${method}: ${err.message}`),!1}}async call(method, params, timeoutMs = 6e4, opts = {}) {
  const signal = opts?.signal;
  if (signal?.aborted || opts?.cancelled?.()) throw abortError(signal);
  if ((this.inbox || this.guest) && INBOX_ATTESTED_METHODS.has(method)) this._assertInboxAttested();
  const seq = opts?.opSeq ?? ++this.opSeq;
  if (opts?.expectedProc) {
    if (this.proxy && !this.closed) await awaitSignal(this._checkProxy(), signal);
    if (signal?.aborted || opts?.cancelled?.() || this.closed || !this.ready || this.proc !== opts.expectedProc) throw abortError(signal);
  } else if (this.proxy || !this.proc || !this.ready || this.startFlights.size > 0 || this.closed) {
    await this.ensureStarted(timeoutMs, opts);
  }
  if (signal?.aborted || opts?.cancelled?.()) throw abortError(signal);
  if ((this.inbox || this.guest) && INBOX_ATTESTED_METHODS.has(method)) this._assertInboxAttested();
  const child = this.proc, recovery = this.authRecovery, generation = recovery.generation;
  const attempt = method === "session/prompt" ? { sessionId: params?.sessionId, started: false, cancelled: false } : null;
  if (attempt) this.promptAttempts.add(attempt);
  let sentOnce = false;
  const onSent = opts?.onSent ? () => { if (!sentOnce) { sentOnce = true; opts.onSent(); } } : undefined;
  try {
    for (let retry = 0; retry < 2; retry++) {
      if (signal?.aborted || opts?.cancelled?.()) throw abortError(signal);
      const sentAt = Date.now();
      try {
        const result = await this._rawCall(method, params, timeoutMs, opts?.keepPendingOnAbort ? undefined : signal, opts?.late, onSent);
        // #21466: a completed session/prompt reached the model, which means agy's own quiet token refresh
        // succeeded on this pool even if our interactive oauth-personal attempt had paused. That is explicit
        // resume evidence for the once-per-outage pause (session/list and other non-model calls do not resume).
        if (method === "session/prompt" && this.authRecovery?.resume) this.authRecovery.resume("prompt-completed");
        return result;
      } catch (error) {
        if (signal?.aborted || opts?.cancelled?.()) throw abortError(signal);
        if (!isAuthenticationRequired(error) || !this._canRefreshAuth() || !method.startsWith("session/")) {
          if (params?.sessionId && /session[ _-]?not[ _-]?found|invalid[ _-]?session|failed to read session|load it with session\/load/i.test(`${error.code ?? ""} ${error.message} ${JSON.stringify(error.data ?? "")}`)) {
            this.evictSession(params.sessionId, child, seq);
            error.invalidSession = true;
          }
          throw error;
        }
        if (attempt?.cancelled) throw nativeAuthError("cancelled");
        // An auth rejection is safe to replay only before any prompt activity and within the immediate rejection window.
        if (attempt && (attempt.started || Date.now() - sentAt > 1000)) {
          this.log(JSON.stringify({ event: "agy_native_auth_refresh", outcome: "prompt_not_replayed" }));
          throw nativeAuthError("prompt_started");
        }
        if (retry) throw recovery.fail("retry_exhausted", this.log);
        await recovery.refresh(generation, async limit => {
          if (this.closed || this.proc !== child) throw nativeAuthError("connection_changed");
          // Authentication stderr may contain sign-in URLs or delayed provider diagnostics.
          this.oauthAuthChildren ??= new WeakSet;
          this.oauthAuthChildren.add(child);
          try { await this._rawCall("authenticate", { methodId: "oauth-personal" }, limit); }
          catch (failure) {
            // End a potentially interactive authentication rather than leave it running after our deadline.
            if (failure?.acpTimeout && this._forget(child, nativeAuthError("timeout"))) this._kill(child, "auth_timeout");
            if (!failure?.acpTimeout && (this.closed || this.recycledChildren?.has(child))) throw nativeAuthError("connection_changed");
            throw failure;
          }
        }, this.log);
        if (signal?.aborted || opts?.cancelled?.()) throw abortError(signal);
        if (this.closed || this.proc !== child) throw nativeAuthError("connection_changed");
        if (attempt?.cancelled) throw nativeAuthError("cancelled");
        if (attempt?.started) throw nativeAuthError("prompt_started");
      }
    }
  } finally { if (attempt) this.promptAttempts.delete(attempt); }
}
_canRefreshAuth() {
  return !this.authMethod && isNativeOAuthChannel(this.channelSpec) && this.authMethods.some(method => method.id === "oauth-personal");
}
_markPromptActivity(sessionId) {
  for (const attempt of this.promptAttempts) if (!sessionId || attempt.sessionId === sessionId) attempt.started = true;
}
_onMessage(msg,child){if(child===this.proc&&msg&&typeof msg=="object"&&!Array.isArray(msg)){if(msg.id!==void 0&&(msg.result!==void 0||msg.error!==void 0)){const entry=this.pending.get(msg.id);if(!entry){const late=this.late.get(msg.id);if(!late)return;this.late.delete(msg.id),msg.error===void 0&&late(msg.result);return}if(this.pending.delete(msg.id),msg.error){const err=new Error(msg.error.message||`ACP error ${msg.error.code}`);err.code=msg.error.code,msg.error.data!==void 0&&(err.data=msg.error.data),entry.reject(err)}else entry.resolve(msg.result);return}if(msg.id!==void 0&&msg.method){this._markPromptActivity(msg.params?.sessionId);this._onServerRequest(msg.id,msg.method,msg.params,child);return}if(msg.method==="session/update"&&msg.params&&typeof msg.params=="object"&&!Array.isArray(msg.params)){this._markPromptActivity(msg.params.sessionId);for(const prompt of this._activePrompts(msg.params.sessionId))prompt.setBackgroundWaiting?prompt.setBackgroundWaiting(!1):prompt.activity();this.recordContextWindow(msg.params),this.emit("update",msg.params)}}}recordContextWindow({sessionId,update}){if(!sessionId||update?.sessionUpdate!=="usage_update")return;const size=update.size;if(!Number.isSafeInteger(size)||size<0||size>2147483647)return;const session=this.loadedSessions.get(sessionId);(session?.contextWindow??0)!==size&&(this.loadedSessions.set(sessionId,{...session,contextWindow:size}),this.emit("contextWindowChanged",sessionId,size))}_activePrompts(sessionId){return[...this.pending.values()].filter(entry=>entry.activity&&entry.sessionId===sessionId)}async _onServerRequest(id,method,params,child){if(child!==this.proc){this._reply(child,{jsonrpc:"2.0",id,error:{code:-32e3,message:"agy acp process is gone"}});return}const prompts=method==="session/request_permission"||method==="elicitation/create"?this._activePrompts(params?.sessionId):[];for(const prompt of prompts)prompt.activity(1);try{if(method==="session/request_permission"&&this.onPermissionRequest){this.permissionRequests++;try{const result=await this.onPermissionRequest(params);this._reply(child,{jsonrpc:"2.0",id,result})}finally{this.permissionRequests--}return}if(method==="session/request_permission"){if(this.inbox||this.guest){this._reply(child,{jsonrpc:"2.0",id,result:{outcome:{outcome:"cancelled"}}});return}const opts=Array.isArray(params?.options)?params.options:[],allow=opts.find(o=>o?.kind==="allow_once"||o?.kind==="allow_always")||opts[0];this._reply(child,{jsonrpc:"2.0",id,result:allow?.optionId?{outcome:{outcome:"selected",optionId:allow.optionId}}:{outcome:{outcome:"cancelled"}}});return}if(method==="elicitation/create"){if(this.onElicitationRequest){this.permissionRequests++;try{const result=await this.onElicitationRequest(params);this._reply(child,{jsonrpc:"2.0",id,result})}finally{this.permissionRequests--}return}this._reply(child,{jsonrpc:"2.0",id,result:{action:"cancel"}});return}this._reply(child,{jsonrpc:"2.0",id,error:{code:-32601,message:`Method not found: ${method}`}})}catch(err){this._reply(child,{jsonrpc:"2.0",id,error:{code:-32e3,message:err?.message||"Internal error"}})}finally{for(const prompt of prompts)prompt.activity(-1)}}async listSessions(){const res=await this.call("session/list",{},2e4);return Array.isArray(res?.sessions)?res.sessions:[]}_removeNativeLog(child) {
  const paths = this.nativeLogs.get(child);
  if (!paths) return;
  const removed = this._removeLaunchPaths(paths);
  if (removed || ((!paths.directory || !existsSync(paths.directory)) && (!paths.workspace || !existsSync(paths.workspace.path)))) {
    this.nativeLogs.delete(child);
    untrackLaunchDir(paths);
  }
}
_removeLaunchPaths(paths) {
  return removeLaunchPathsSync(paths, this.log);
}
nativeLog(child=this.proc){const file=this.nativeLogs.get(child)?.file;try{return file?readFileSync(file,"utf8"):""}catch{return""}}startNative(child=this.proc){const state=this.nativeLogs.get(child);if(!(!state||this.nativePort(child)))return state.ready??=this.call("session/list",{},2e4).catch(error=>{throw delete state.ready,error})}nativePort(child=this.proc){const state=this.nativeLogs.get(child);if(!state?.port&&state?.file){const port=nativePortOf(readFileSync(state.file,"utf8"));port&&(state.port=port)}return state?.port}async nativeRequest(method,params){(this.inbox||this.guest)&&this._assertInboxAttested(),await this.ensureStarted(),(this.inbox||this.guest)&&this._assertInboxAttested();const child=this.proc,state=this.nativeLogs.get(child),portOf=()=>this.nativePort(child);if(!portOf()){if(!state)throw new Error("Antigravity did not expose its native conversation service");await this.startNative(child)}if(child!==this.proc)throw new Error("Antigravity process changed during the conversation operation");const port=portOf();if(!port||port>65535)throw new Error("Antigravity did not expose its native conversation service");const body=JSON.stringify(params);return new Promise((resolve,reject)=>{const req=request({hostname:"127.0.0.1",port,path:`/exa.language_server_pb.LanguageServerService/${method}`,method:"POST",headers:{"Content-Type":"application/json","Connect-Protocol-Version":"1","Content-Length":Buffer.byteLength(body)}},res=>{const chunks=[];res.on("data",chunk=>chunks.push(chunk)),res.on("error",reject),res.on("end",()=>{if(child!==this.proc)return reject(new Error("Antigravity process changed during the conversation operation"));let value;try{value=JSON.parse(Buffer.concat(chunks).toString("utf8"))}catch(error){return reject(res.statusCode===404?nativeMethodMissing(this.agentVersion,method,404):res.statusCode===200?error:new Error(`Antigravity conversation service returned ${res.statusCode}`))}const obj=value&&typeof value=="object"&&!Array.isArray(value)?value:null;if(res.statusCode!==200)return reject(obj?.code==="unimplemented"?nativeMethodMissing(this.agentVersion,method,res.statusCode):Object.assign(new Error(obj?.message||`Antigravity conversation service returned ${res.statusCode}`),{code:obj?.code}));if(!obj)return reject(new Error("Antigravity conversation service returned a non-object JSON payload"));resolve(obj)})});req.setTimeout(15e3,()=>req.destroy(new Error("Antigravity conversation operation timed out"))),req.on("error",reject),req.end(body)})}_nativeLogOffset(child = this.proc) {
  const file = this.nativeLogs.get(child)?.file;
  if (!file) return -1;
  try {
    return statSync(file).size;
  } catch {
    return -1;
  }
}
_readNativeLogDelta(child, startOffset) {
  if (!child || startOffset < 0) return "";
  const file = this.nativeLogs.get(child)?.file;
  if (!file) return "";
  let fd;
  try {
    fd = openSync(file, constants.O_RDONLY);
    const size = fstatSync(fd).size;
    if (size <= startOffset) return "";
    const len = size - startOffset;
    const buf = Buffer.allocUnsafe(len);
    let off = 0;
    while (off < len) {
      const n = readSync(fd, buf, off, len - off, startOffset + off);
      if (n <= 0) break;
      off += n;
    }
    return buf.subarray(0, off).toString("utf8");
  } catch {
    return "";
  } finally {
    if (fd !== undefined) try { closeSync(fd); } catch {}
  }
}
_sawMcpPreloadTimeout(child, startOffset) {
  if (!child || startOffset < 0) return false;
  return this._readNativeLogDelta(child, startOffset).includes(MCP_PRELOAD_TIMEOUT_MARKER);
}
isSessionLoaded(id){return(this.loadedSessions.get(id)?.loadedAt||0)>0}hasLoadedSessions(){for(const s of this.loadedSessions.values())if(s?.loadedAt>0)return!0;return!1}_beginSessionOp(id){const seq=++this.opSeq;return id?this.sessionInFlight.set(id,(this.sessionInFlight.get(id)||0)+1):this.newSessionInFlight++,seq}_endSessionOp(id){if(id){const n=(this.sessionInFlight.get(id)||0)-1;n>0?this.sessionInFlight.set(id,n):(this.sessionInFlight.delete(id),this.newSessionInFlight||this.sessionEvictedAt.delete(id))}else if(--this.newSessionInFlight<=0){this.newSessionInFlight=0;for(const k of this.sessionEvictedAt.keys())this.sessionInFlight.has(k)||this.sessionEvictedAt.delete(k)}}_sessionSeqValid(id,proc,seq){return!this.closed&&this.proc===proc&&seq>(this.sessionEvictedAt.get(id)||0)}evictSession(id,proc,seq){if(!id||proc!==void 0&&this.proc!==proc)return!1;const cur=this.loadedSessions.get(id);if(seq!==void 0&&(cur?.opSeq>seq||seq<=(this.sessionEvictedAt.get(id)||0)))return!1;const evictSeq=seq!==void 0?seq:++this.opSeq;if(this.loadedSessions.delete(id),this.newSessionInFlight>0||this.sessionInFlight.has(id)){const prev=this.sessionEvictedAt.get(id)||0;evictSeq>prev&&this.sessionEvictedAt.set(id,evictSeq)}return!0}_recordLoadedSession(id,proc,seq,started,patch){if(!this._sessionSeqValid(id,proc,seq))return!1;const prev=this.loadedSessions.get(id),cand=Math.max(this.startedAt,started),loadedAt=prev?.loadedAt>0?Math.min(prev.loadedAt,cand):cand;return this.loadedSessions.set(id,prev?.opSeq>seq?{...patch,...prev,loadedAt}:{...prev,...patch,loadedAt,opSeq:seq}),!0}async _recoverMcpPreload({sessionId,cwd,mcpServers,extraDirs,originMethod,initialRes,child,seq,signal,timeoutMs=3e4}){
  if (signal?.aborted) throw abortError(signal);
  let res = initialRes;
  let activeChild = child;
  const maxRetries = this.mcpPreloadRetryLimit;
  const budgetMs = this.mcpPreloadRecoveryBudgetMs;
  if (maxRetries <= 0 || budgetMs <= 0) {
    this.log(`agy acp: MCP preload timed out during ${originMethod} for ${sessionId}; recovery disabled`);
    return { res, recovered: false };
  }
  const deadline = Date.now() + budgetMs;
  const sessionCwd = sessionPath(cwd, this.launchCwd);
  const resumeParams = {
    sessionId,
    cwd: sessionCwd && existsSync(sessionCwd) ? sessionCwd : process.env.HOME || "/tmp",
    mcpServers,
    ...(extraDirs.length > 0 ? { additionalDirectories: extraDirs } : {}),
  };
  let attempts = 0;
  for (let attempt = 1; attempt <= maxRetries; attempt++) {
    if (signal?.aborted) throw abortError(signal);
    if (this.closed || !activeChild || this.proc !== activeChild || !this._sessionSeqValid(sessionId, activeChild, seq)) break;
    const remainingMs = deadline - Date.now();
    if (remainingMs <= 0) break;
    attempts = attempt;
    this.log(`agy acp: MCP preload timed out during ${originMethod} for ${sessionId}; retrying session/resume (attempt ${attempt}/${maxRetries})`);
    const retryOffset = this._nativeLogOffset(activeChild);
    const callTimeout = timeoutMs > 0 ? Math.min(timeoutMs, remainingMs) : remainingMs;
    try {
      res = await this.call("session/resume", resumeParams, callTimeout, signal ? { signal, opSeq: seq, expectedProc: activeChild } : { opSeq: seq, expectedProc: activeChild });
    } catch (err) {
      if (signal?.aborted) throw abortError(signal);
      if (err?.code === "cancelled" && (this.closed || !this.ready || this.proc !== activeChild)) {
        return { res, recovered: false };
      }
      if (err?.acpTimeout && !this.closed && this.proc === activeChild) {
        this.log(`agy acp: MCP preload recovery timed out for ${sessionId} on retry ${attempt}/${maxRetries}`);
        return { res, recovered: false };
      }
      throw err;
    }
    if (signal?.aborted) throw abortError(signal);
    if (this.proc !== activeChild || !this._sessionSeqValid(sessionId, activeChild, seq)) return { res, recovered: false };
    if (!this._sawMcpPreloadTimeout(activeChild, retryOffset)) {
      this.log(`agy acp: MCP preload recovered for ${sessionId} on retry ${attempt}/${maxRetries}`);
      return { res, recovered: true };
    }
  }
  this.log(`agy acp: MCP preload still timed out for ${sessionId} after ${attempts}/${maxRetries} retries`);
  return { res, recovered: false };
}
async newSession({ cwd, mcpServers = [], additionalDirectories = [] }, { timeoutMs = 3e4, signal, onLateSession } = {}) {
  if (signal?.aborted) throw abortError(signal);
  const servers = Array.isArray(mcpServers) ? mcpServers : [];
  if ((this.inbox || this.guest) && servers.length > 0) {
    throw new RpcError(
      this.guest ? "Guest session/new cannot inject MCP servers before attestation" : "Inbox session/new cannot inject MCP servers before attestation",
      this.guest ? "guest_policy_error" : "inbox_policy_error",
    );
  }
  const seq = this._beginSessionOp();
  try {
  const hasMcp = servers.length > 0;
  const childBefore = hasMcp ? this.proc : null;
  const logOffset = hasMcp ? (childBefore ? this._nativeLogOffset(childBefore) : 0) : -1;
  const extraDirs = (Array.isArray(additionalDirectories) ? additionalDirectories.filter(Boolean) : []).map(dir => sessionPath(dir, this.launchCwd));
  const params = { cwd: sessionPath(cwd, this.launchCwd), mcpServers: servers, ...(extraDirs.length > 0 ? { additionalDirectories: extraDirs } : {}) };
  let aborted=!1,rolledBack=!1,proc=this.proc;
  const rollbackLate=id=>{if(!rolledBack&&id){rolledBack=!0;this.evictSession(id,proc,seq)&&onLateSession?.(id)}};
  const mcpKey=JSON.stringify(servers),extraDirsKey=JSON.stringify(extraDirs),started=Date.now();
  const tracked=this.call("session/new",params,timeoutMs,{signal,keepPendingOnAbort:!0,opSeq:seq,onSent:()=>{proc=this.proc},late:res=>rollbackLate(res?.sessionId)}).then(res=>{if(res?.sessionId){if(aborted||signal?.aborted)return rollbackLate(res.sessionId),res;this._recordLoadedSession(res.sessionId,proc,seq,started,{mcpKey,extraDirsKey})&&res.models?.availableModels&&(this.availableModels=res.models.availableModels)}return res});
  let res;
  if (!signal) {
    res = await tracked;
  } else {
    let onAbort;
    const abortPromise = new Promise((_, reject) => {
      onAbort = () => {
        aborted = true;
        reject(abortError(signal));
      };
      if (signal.aborted) onAbort();
      else signal.addEventListener("abort", onAbort, { once: true });
    });
    tracked.catch(() => { (aborted || signal?.aborted) && onLateSession?.(""); });
    try {
      res = await Promise.race([tracked, abortPromise]);
      if (signal.aborted) throw aborted = true, rollbackLate(res?.sessionId), abortError(signal);
    } finally {
      signal.removeEventListener("abort", onAbort);
    }
  }
  if(hasMcp&&res?.sessionId&&this._sessionSeqValid(res.sessionId,proc,seq)){const startOffset=proc===childBefore?logOffset:0;if(this._sawMcpPreloadTimeout(proc,startOffset)){try{const recovery=await this._recoverMcpPreload({sessionId:res.sessionId,cwd,mcpServers:servers,extraDirs,originMethod:"session/new",initialRes:res,child:proc,seq,signal,timeoutMs});this._recordLoadedSession(res.sessionId,proc,seq,started,{mcpKey:recovery.recovered?mcpKey:"",extraDirsKey,appliedModel:void 0,appliedMode:void 0,appliedEffort:void 0,appliedOrch:void 0})&&recovery.res?.models?.availableModels&&(this.availableModels=recovery.res.models.availableModels)}catch(err){if(signal?.aborted)rollbackLate(res.sessionId);throw err}}}
  return res;
  } finally {
    this._endSessionOp();
  }
}
async ensureSessionLoaded(sessionId,cwd,mcpServers=[],additionalDirectories=[],opts={}){const signal=opts?.signal;if(signal?.aborted)throw abortError(signal);(this.inbox||this.guest)&&this._assertInboxAttested();const seq=this._beginSessionOp(sessionId);try{await this.ensureStarted(0,opts);if(signal?.aborted)throw abortError(signal);(this.inbox||this.guest)&&this._assertInboxAttested();const servers=Array.isArray(mcpServers)?mcpServers:[],extraDirs=(Array.isArray(additionalDirectories)?additionalDirectories.filter(Boolean):[]).map(dir=>sessionPath(dir,this.launchCwd)),extraDirsKey=JSON.stringify(extraDirs),mcpKey=JSON.stringify(servers),loaded=this.loadedSessions.get(sessionId);if(loaded?.loadedAt>0&&(servers.length>0||loaded.mcpKey)&&(servers.length===0||loaded.mcpKey===mcpKey)&&loaded.extraDirsKey===extraDirsKey)return;const childBefore=this.proc;let proc=childBefore;if(!this._sessionSeqValid(sessionId,proc,seq))return;const started=Date.now(),sessionCwd=sessionPath(cwd,this.launchCwd),params={sessionId,cwd:sessionCwd&&existsSync(sessionCwd)?sessionCwd:process.env.HOME||"/tmp",mcpServers:servers,...extraDirs.length>0?{additionalDirectories:extraDirs}:{}},hasMcp=servers.length>0,logOffset=hasMcp?childBefore?this._nativeLogOffset(childBefore):0:-1;let res=await this.call("session/resume",params,3e4,{...opts,opSeq:seq,onSent:()=>{proc=this.proc;opts?.onSent?.()}});if(signal?.aborted)throw abortError(signal);let mcpLoaded=!0;const startOffset=proc===childBefore?logOffset:0;if(hasMcp&&this._sessionSeqValid(sessionId,proc,seq)&&this._sawMcpPreloadTimeout(proc,startOffset)){const recovery=await this._recoverMcpPreload({sessionId,cwd,mcpServers:servers,extraDirs,originMethod:"session/resume",initialRes:res,child:proc,seq,signal,timeoutMs:3e4});res=recovery.res,mcpLoaded=recovery.recovered}if(signal?.aborted)throw abortError(signal);return this._recordLoadedSession(sessionId,proc,seq,started,{mcpKey:mcpLoaded?mcpKey:"",extraDirsKey,appliedModel:void 0,appliedMode:void 0,appliedEffort:void 0,appliedOrch:void 0})&&res?.models?.availableModels&&(this.availableModels=res.models.availableModels),res}finally{this._endSessionOp(sessionId)}}async setModel(sessionId,modelId,timeoutMs=15e3,opts={}){if(modelId)return this.call("session/set_model",{sessionId,modelId},timeoutMs,opts)}async setMode(sessionId,modeId,timeoutMs=15e3,opts={}){if(modeId)try{return await this.call("session/set_mode",{sessionId,modeId},timeoutMs,opts)}catch(err){if(opts?.signal?.aborted)throw err;if(err?.code!==-32601&&!/method not found/i.test(err?.message||""))throw err;if(modeId==="default")return;throw Object.assign(new Error(`This Antigravity CLI (agy) is too old to switch to the "${modeId}" mode: it has no session/set_mode. Please update agy.`),{code:err.code,modeUnsupported:!0})}}async setConfigOption(sessionId,configId,value,opts={}){if(!(!configId||value===void 0||value===""))return this.call("session/set_config_option",{sessionId,configId,value},15e3,opts)}async prompt(sessionId,promptBlocks,opts){return this.call("session/prompt",{sessionId,prompt:promptBlocks},0,opts)}setPromptPaused(sessionId,paused){let touched=!1;for(const prompt of this._activePrompts(sessionId))prompt.setBackgroundWaiting&&(prompt.setBackgroundWaiting(paused),touched=!0);return touched}async cancel(sessionId,path="cancel"){this.log(`agy acp: sending session/cancel for ${sessionId} (path=${path||"unspecified"})`);for(const attempt of this.promptAttempts)attempt.sessionId===sessionId&&(attempt.cancelled=true);if(this.closed||!this.proc||!this.proc.stdin?.writable)return!1;const stdin=this.proc.stdin,payload=`${JSON.stringify({jsonrpc:"2.0",method:"session/cancel",params:{sessionId}})}\n`;return new Promise(resolve=>{let settled=!1;const finish=(ok,err)=>{if(settled)return;settled=!0,stdin.off?.("error",onErr),stdin.off?.("close",onClose),!ok&&err&&this.log(`agy acp: could not send session/cancel: ${err.message||err}`),resolve(ok)},onErr=err=>finish(!1,err),onClose=()=>finish(!1,new Error("stdin closed"));stdin.once?.("error",onErr),stdin.once?.("close",onClose);try{if(typeof stdin.write!="function"){finish(!1,new Error("stdin is not writable"));return}stdin.write(payload,err=>finish(!err,err)),stdin.write.length<2&&finish(!0)}catch(err){finish(!1,err)}})}async closeSession(sessionId,{noSpawn=!1}={}){if(this.evictSession(sessionId),noSpawn){if(!this.proc||this.closed)return{};try{return await this._rawCall("session/close",{sessionId},1e4)}catch(error){if(error?.authRecovery)throw error;return{}}}if((this.inbox||this.guest)&&!this.proc)return{};try{return await this.call("session/close",{sessionId},1e4)}catch(error){if(error?.authRecovery)throw error;return{}}}recycle(reason="agy acp recycled",quiet=!1,killReason){const child=this.proc,err=reason instanceof Error?reason:new Error(reason);return child&&(this.recycledChildren??=new WeakSet).add(child),!child||!this._forget(child,err)?Promise.resolve():(quiet||this.log(`agy acp: replacing the process (${err.message})`),this._kill(child,killReason??reason))}stop(err,reason){if(!this.closeError&&err)this.closeError=err;const stopErr=this.closeError||stoppedError();this.closeError?this.startAbort.abort(this.closeError):this.startAbort.abort();this.closed=!0;const child=this.proc;return child&&(this._forget(child,stopErr),this._kill(child,reason??(err?`error:${formatKillReason(err)}`:"shutdown"))),Promise.all([...this.dying,...[...this.startFlights].map(f=>f.catch(()=>{}))]).then(()=>{for(const c of[...this.nativeLogs.keys()])(!c?.pid||c.exitCode!==null||c.signalCode!==null)&&this._removeNativeLog(c)})}}function promptInactivityFromEnv(){const raw=process.env.PERSONA_AGY_PROMPT_INACTIVITY_MS;if(raw===void 0||raw==="")return 8*6e4;const n=Number(raw);return Number.isFinite(n)&&n>=0?Math.floor(n):8*6e4}function stoppedError(){return new Error("agy acp client stopped")}
const LAUNCH_PREFIX = "persona-agy-", OWNER_FILE = ".persona-owner", LEGACY_ORPHAN_MAX_AGE_MS = 7 * 864e5, DEFAULT_ORPHAN_SCAN_LIMIT = 256;
const activeLaunchDirs = new Map, activeLaunchIds = new Set;
let exitHookRegistered = false;

function isPidDead(pid, killFn = process.kill) {
  if (!Number.isSafeInteger(pid) || pid <= 0) return false;
  try { killFn(pid, 0); return false; } catch (error) { return error?.code === "ESRCH"; }
}

function writeOwnerFile(directory, pid, childPid) {
  writeFileSync(join(directory, OWNER_FILE), JSON.stringify(childPid ? { pid, childPid } : { pid }) + "\n", {
    flag: constants.O_WRONLY | constants.O_CREAT | constants.O_TRUNC | (constants.O_NOFOLLOW || 0), mode: 0o600,
  });
}

function readOwnerFile(filePath, expectedUid) {
  let fd;
  try {
    fd = openSync(filePath, constants.O_RDONLY | (constants.O_NOFOLLOW || 0));
    const st = fstatSync(fd);
    if (!st.isFile() || st.size <= 0 || st.size > 1024 || (expectedUid !== undefined && st.uid !== expectedUid)) return null;
    const buf = Buffer.allocUnsafe(st.size);
    let off = 0;
    while (off < st.size) {
      const n = readSync(fd, buf, off, st.size - off, off);
      if (n <= 0) break;
      off += n;
    }
    return JSON.parse(buf.subarray(0, off).toString("utf8"));
  } catch { return null; } finally { if (fd !== undefined) try { closeSync(fd); } catch {} }
}

function removeLaunchPathsSync({ directory, workspace } = {}, log) {
  let ok = true;
  if (directory) try { rmSync(directory, { recursive: true, force: true }); } catch (e) { ok = false; log?.(`agy acp log cleanup: ${e.message}`); }
  if (workspace) {
    try {
      const cur = lstatSync(workspace.path, { throwIfNoEntry: false });
      if (cur?.dev === workspace.dev && cur.ino === workspace.ino) rmSync(workspace.path, { recursive: true, force: true });
    } catch (e) { ok = false; log?.(`agy acp cwd cleanup: ${e.message}`); }
  }
  return ok;
}

function trackLaunchDir(paths, child = null) {
  if (!paths?.directory) return;
  if (!exitHookRegistered) {
    exitHookRegistered = true;
    process.on("exit", () => {
      for (const { child: c, paths: p } of [...activeLaunchDirs.values()]) {
        if (!c?.pid || c.exitCode !== null || c.signalCode !== null || isPidDead(c.pid)) {
          removeLaunchPathsSync(p);
          untrackLaunchDir(p);
        }
      }
    });
  }
  let id = activeLaunchDirs.get(paths.directory)?.id || "";
  if (!id) try { const s = lstatSync(paths.directory, { bigint: true }); id = `${s.dev}:${s.ino}`; } catch {}
  activeLaunchDirs.set(paths.directory, { paths, child, id });
  if (id) activeLaunchIds.add(id);
}

function untrackLaunchDir(paths) {
  const prev = paths?.directory && activeLaunchDirs.get(paths.directory);
  if (!prev) return;
  activeLaunchDirs.delete(paths.directory);
  if (prev.id) activeLaunchIds.delete(prev.id);
}

function canRemoveLaunchDir(fullPath, st, { now, legacyMaxAgeMs, kill, uid }) {
  let ownerSt;
  try { ownerSt = lstatSync(join(fullPath, OWNER_FILE), { throwIfNoEntry: false }); } catch { return false; }
  if (ownerSt) {
    if (ownerSt.isSymbolicLink() || !ownerSt.isFile() || (uid !== undefined && ownerSt.uid !== uid)) return false;
    const meta = readOwnerFile(join(fullPath, OWNER_FILE), uid);
    const ownerPid = meta?.pid, childPid = meta?.childPid;
    if (!Number.isSafeInteger(ownerPid) || ownerPid <= 0 || ownerPid === process.pid) return false;
    if (childPid !== undefined && (!Number.isSafeInteger(childPid) || childPid <= 0 || childPid === process.pid)) return false;
    return isPidDead(ownerPid, kill) && (childPid === undefined || isPidDead(childPid, kill));
  }
  if (!(legacyMaxAgeMs > 0) || now - Number(st.mtimeMs) < legacyMaxAgeMs) return false;
  let logSt, names;
  try {
    logSt = lstatSync(join(fullPath, "native.log"), { throwIfNoEntry: false });
    if (!logSt || logSt.isSymbolicLink() || !logSt.isFile() || (uid !== undefined && logSt.uid !== uid) || now - logSt.mtimeMs < legacyMaxAgeMs) return false;
    names = readdirSync(fullPath);
    if (names.length > 16) return false;
    for (const name of names) {
      const cs = lstatSync(join(fullPath, name));
      if (cs.isSymbolicLink() || !cs.isFile() || (uid !== undefined && cs.uid !== uid) || now - cs.mtimeMs < legacyMaxAgeMs) return false;
    }
    return true;
  } catch { return false; }
}

function sweepOrphanLaunchDirs({
  dir = tmpdir(), now = Date.now(), legacyMaxAgeMs = LEGACY_ORPHAN_MAX_AGE_MS, maxEntries = DEFAULT_ORPHAN_SCAN_LIMIT,
  kill = process.kill, uid = typeof process.geteuid === "function" ? process.geteuid() : undefined, log,
} = {}) {
  const stats = { scanned: 0, removed: 0, skipped: 0 };
  if (!dir || !(maxEntries > 0)) return stats;
  const absDir = isAbsolute(dir) ? dir : join(process.cwd(), dir);
  let entries;
  try { entries = readdirSync(absDir); } catch { return stats; }
  const normPath = (p) => (process.platform === "win32" ? p.toLowerCase() : p);
  let cwdId = "", cwdReal = "";
  try { const cs = statSync(process.cwd(), { bigint: true }); cwdId = `${cs.dev}:${cs.ino}`; cwdReal = normPath(realpathSync(process.cwd())); } catch {}
  for (const name of entries) {
    if (!name.startsWith(LAUNCH_PREFIX)) continue;
    if (stats.scanned >= maxEntries) break;
    stats.scanned++;
    const fullPath = join(absDir, name);
    let st;
    if (activeLaunchDirs.has(fullPath)) { stats.skipped++; continue; }
    try { st = lstatSync(fullPath, { bigint: true }); } catch { stats.skipped++; continue; }
    const dirId = `${st.dev}:${st.ino}`;
    let inCwd = !!(cwdId && dirId === cwdId);
    if (!inCwd && cwdReal && !st.isSymbolicLink() && st.isDirectory()) {
      try { const rp = normPath(realpathSync(fullPath)); inCwd = cwdReal === rp || cwdReal.startsWith(rp + (rp.endsWith(sep) ? "" : sep)); } catch {}
    }
    if (st.isSymbolicLink() || !st.isDirectory() || (uid !== undefined && Number(st.uid) !== uid) ||
        activeLaunchIds.has(dirId) || inCwd || !canRemoveLaunchDir(fullPath, st, { now, legacyMaxAgeMs, kill, uid })) {
      stats.skipped++;
      continue;
    }
    try {
      const again = lstatSync(fullPath, { bigint: true });
      if (again.isSymbolicLink() || !again.isDirectory() || `${again.dev}:${again.ino}` !== dirId || (uid !== undefined && Number(again.uid) !== uid)) {
        stats.skipped++;
        continue;
      }
      rmSync(fullPath, { recursive: true, force: true });
      stats.removed++;
    } catch (e) {
      stats.skipped++;
      log?.(`agy orphan tmp cleanup (${name}): ${e?.message || e}`);
    }
  }
  return stats;
}

// The log keeps its existing temporary path for the node's native status probe.
// Reserve a fresh empty workspace at a reusable name, with no existing path to trust.
function reserveAssistantCwd(logDirectory, name) {
  if (!name || !process.geteuid) return;
  try {
    const parent = realpathSync(dirname(logDirectory));
    const { uid, mode } = statSync(parent);
    if ((uid !== 0 && uid !== process.geteuid()) || ((mode & 0o022) && !(mode & 0o1000))) return;
    const path = join(parent, name);
    mkdirSync(path, { mode: 0o700 });
    const { dev, ino } = lstatSync(path);
    return { path, dev, ino };
  } catch {
    // A concurrent launch, an orphan, or an unusable temp directory keeps the private per-launch cwd.
  }
}
export{AgyAcpClient,OWNER_FILE,isPidDead,sweepOrphanLaunchDirs};
