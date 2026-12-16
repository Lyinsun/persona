/*
================================================================================
MODULE CHARTER: Ambiguous Read-Only Script Gate Relaxation (AST-Verified)
================================================================================
1. Responsibilities & Boundaries:
   - Implements the opt-in assistant.command_gate.relax_ambiguous_script_gate
     policy (and built-in rule ID "ambiguous_script_gate") inside package node.
   - Eliminates false-positive "script_unknown" Feishu approval cards on purely
     read-only local inspection/probe commands that merely mention a gated tool
     name (such as `which ol lark-cli`, `command -v lark-cli`, `type -a ol`,
     `ls`, `cat`, `grep`, `rg`, `head`, `tail`, `find` read-only) without
     executing any gated write or opaque interpreter.
   - Explicit non-responsibilities: never approves gated writes, never relaxes
     credentials/secret denials, never bypasses Space/Remote/Guest/Inbox/Plan
     boundaries, and never alters default behavior when disabled.

2. Extension Points:
   - Controlled via proto.CommandGatePolicy.RelaxAmbiguousScriptGate (default
     false) or BuiltinRuleDisabled(BuiltinRuleAmbiguousScriptGate).

3. Legacy Compatibility:
   - Complete no-op when RelaxAmbiguousScriptGate is false and built-in rule
     "ambiguous_script_gate" is not disabled, preserving 100% legacy behavior.

4. Failure Modes & Security Invariants:
   - AST-first fail-closed design (mvdan.cc/sh/v3/syntax): unparseable shell
     syntax always returns false (stays behind confirmation card).
   - Rejects all shells/interpreters/wrappers (sh, bash, zsh, python, node,
     perl, ruby, lua, php, awk, eval, source, xargs, exec, sudo, ssh, env,
     nohup, setsid, trap, curl, wget), all dynamic command names ($CMD, globs),
     all function definitions, coprocs, background jobs, arithmetic/process
     substitutions, heredocs/here-strings, executable-loading env assignments
     (PATH, LD_*, DYLD_*, BASH_ENV, HOME, LARKSUITE_CLI_PROFILE), and all
     output file redirections other than /dev/null or 2>&1 / 1>&2.
   - Only bare names or standard system paths (/bin, /usr/bin, /usr/local/bin,
     /opt/homebrew/bin) match the read-only probe allowlist, preventing local
     ./which or /tmp/which trojan binaries from qualifying.
   - Per-command flag guards block side-effecting options (find -exec/-delete,
     rg --pre, sort -o/--compress-program, uniq output file, date -s, sed -i,
     command without -v/-V, git write subcommands or -c overrides).
   - Every AST call to a gated command or lark-cli must correspond 1:1 to a
     verified, rule-allowed read call in larkVerdict.calls.

5. Verification & Rollback:
   - Verified by server/internal/node/larkgate_ambiguous_script_test.go covering
     positive read-only probes, anti-bypass attacks (pipes, subshells, command
     substitutions, wrappers, find -exec, redirects, dynamic argv0), and
     default-off backward compatibility.
   - Safe to roll back by setting relax_ambiguous_script_gate: false in
     manager.json (hot-reloaded within 5s or SIGHUP).
================================================================================
*/

package node

import (
	"path/filepath"
	"strings"

	"github.com/nwverse/persona/server/internal/proto"
	"mvdan.cc/sh/v3/syntax"
)

// BuiltinRuleAmbiguousScriptGate is the named built-in rule ID for the conservative
// ambiguous script_unknown gate on read-only probe scripts mentioning gated tool names.
const BuiltinRuleAmbiguousScriptGate = "ambiguous_script_gate"

var ambiguousScriptReadOnlyProbes = map[string]bool{
	"which": true, "type": true, "command": true,
	"ls": true, "stat": true, "file": true, "readlink": true, "realpath": true,
	"dirname": true, "basename": true,
	"cat": true, "head": true, "tail": true, "wc": true,
	"grep": true, "egrep": true, "fgrep": true, "rg": true,
	"sort": true, "uniq": true, "cut": true, "tr": true, "column": true,
	"echo": true, "printf": true, "true": true, "false": true,
	"test": true, "[": true, "[[": true,
	"pwd": true, "id": true, "whoami": true, "uname": true, "hostname": true,
	"date": true, "seq": true, "ps": true, "pgrep": true,
	"find": true, "diff": true, "cmp": true,
	"md5sum": true, "sha256sum": true, "shasum": true,
	"jq": true, "sed": true, "git": true,
}

var ambiguousScriptAllowedExecPrefixes = []string{
	"/bin/",
	"/usr/bin/",
	"/usr/local/bin/",
	"/opt/homebrew/bin/",
}

// canRelaxAmbiguousScriptGate reports whether rawCommand is statically proven by AST inspection
// to contain only safe read-only probes/utilities (and optionally verified rule-allowed gate reads)
// with zero gated writes, zero opaque interpreters, and zero unsafe side effects.
func canRelaxAmbiguousScriptGate(
	policy proto.CommandGatePolicy,
	cfg proto.AssistantLark,
	v larkVerdict,
	rawCommand string,
	cwd string,
	mode string,
	origin string,
	confirmWrites, guest, gateWriteFound, boundary bool,
	secretCheck func(rawPath, cwd string) bool,
) bool {
	if !policy.RelaxAmbiguousScriptGate {
		return false
	}
	if confirmWrites || guest || origin == originInbox || mode == proto.ModePlan {
		return false
	}
	if v.deny != "" || v.executableEnv || gateWriteFound || boundary || v.cliWrite || len(v.unread) > 0 {
		return false
	}
	for _, c := range v.calls {
		if c.unverified || !larkCallRead(cfg.Gates, c) || larkDecision(cfg, c) != "allow" || !larkCallCanBypass(cfg.Gates, c) {
			return false
		}
	}
	if strings.TrimSpace(rawCommand) == "" {
		return false
	}
	tree, err := syntax.NewParser().Parse(strings.NewReader(rawCommand), "")
	if err != nil || tree == nil || len(tree.Stmts) == 0 {
		return false
	}

	safe := true
	astGatedCalls := 0
	syntax.Walk(tree, func(node syntax.Node) bool {
		if !safe || node == nil {
			return false
		}
		switch x := node.(type) {
		case *syntax.ParamExp, *syntax.CmdSubst, *syntax.FuncDecl, *syntax.CoprocClause, *syntax.ArithmExp, *syntax.ProcSubst:
			safe = false
			return false
		case *syntax.Stmt:
			if x.Background || x.Coprocess {
				safe = false
				return false
			}
		case *syntax.Redirect:
			if !ambiguousScriptSafeRedirect(x, cwd, secretCheck) {
				safe = false
				return false
			}
		case *syntax.CallExpr:
			for _, assign := range x.Assigns {
				if assign != nil && assign.Name != nil && isUnsafeAmbiguousScriptEnv(assign.Name.Value) {
					safe = false
					return false
				}
			}
			if len(x.Args) == 0 {
				return true
			}
			argv0, dyn0 := executionWord(x.Args[0])
			if dyn0 || argv0 == "" || dynamicCommandName(argv0) {
				safe = false
				return false
			}
			if strings.HasPrefix(argv0, "=") {
				// Reject zsh `=cmd` prefix expansion to stay fail-closed.
				safe = false
				return false
			}
			if gateOf(cfg.Gates, argv0) >= 0 || isLarkCLI(argv0) {
				astGatedCalls++
				if len(v.calls) == 0 {
					safe = false
					return false
				}
				return true
			}
			if !ambiguousScriptSafeProbeCall(argv0, x.Args[1:], cwd, secretCheck) {
				safe = false
				return false
			}
		}
		return true
	})
	if !safe {
		return false
	}
	if astGatedCalls != len(v.calls) {
		return false
	}
	return true
}

func isUnsafeAmbiguousScriptEnv(name string) bool {
	if isCustomRuleExecEnvName(name) {
		return true
	}
	switch name {
	case "HOME", "LARKSUITE_CLI_PROFILE", "PYTHONPATH", "NODE_OPTIONS", "PERL5OPT", "RUBYOPT":
		return true
	}
	return false
}

func ambiguousScriptSafeRedirect(rd *syntax.Redirect, cwd string, secretCheck func(rawPath, cwd string) bool) bool {
	if rd == nil || rd.Word == nil {
		return false
	}
	switch rd.Op {
	case syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
		return false
	case syntax.DplOut, syntax.DplIn:
		target, dyn := executionWord(rd.Word)
		if dyn || (target != "1" && target != "2") {
			return false
		}
		if rd.N != nil && rd.N.Value != "1" && rd.N.Value != "2" {
			return false
		}
		return true
	case syntax.RdrIn:
		target, dyn := executionWord(rd.Word)
		if dyn || target == "" {
			return false
		}
		if secretCheck != nil && secretCheck(target, cwd) {
			return false
		}
		return true
	case syntax.RdrOut, syntax.AppOut, syntax.ClbOut, syntax.RdrAll, syntax.AppAll:
		target, dyn := executionWord(rd.Word)
		return !dyn && target == "/dev/null"
	default:
		return false
	}
}

func ambiguousScriptAllowedExecPath(argv0 string) (string, bool) {
	if !strings.Contains(argv0, "/") {
		return argv0, true
	}
	cleaned := filepath.Clean(argv0)
	for _, prefix := range ambiguousScriptAllowedExecPrefixes {
		if strings.HasPrefix(cleaned, prefix) && filepath.Dir(cleaned)+"/" == prefix {
			return filepath.Base(cleaned), true
		}
	}
	return "", false
}

func ambiguousScriptSafeProbeCall(argv0 string, argNodes []*syntax.Word, cwd string, secretCheck func(rawPath, cwd string) bool) bool {
	base, ok := ambiguousScriptAllowedExecPath(argv0)
	if !ok || !ambiguousScriptReadOnlyProbes[base] {
		return false
	}
	args := make([]string, len(argNodes))
	dyn := make([]bool, len(argNodes))
	for i, w := range argNodes {
		args[i], dyn[i] = executionWord(w)
		if dyn[i] {
			return false
		}
		if secretCheck != nil && args[i] != "" && !strings.HasPrefix(args[i], "-") {
			if secretCheck(args[i], cwd) {
				return false
			}
		}
	}
	switch base {
	case "command":
		return ambiguousScriptSafeCommandLookup(args, dyn)
	case "type":
		for i, a := range args {
			if dyn[i] {
				continue
			}
			if a == "--" {
				break
			}
			if strings.HasPrefix(a, "-") && a != "-a" && a != "-f" && a != "-p" && a != "-P" && a != "-t" && a != "-w" {
				return false
			}
		}
		return true
	case "find":
		return ambiguousScriptSafeFind(args, dyn)
	case "rg":
		return ambiguousScriptSafeRG(args, dyn)
	case "sort":
		for _, d := range dyn {
			if d {
				return false
			}
		}
		return isSafeFilterInvocation("sort", args)
	case "uniq":
		for _, d := range dyn {
			if d {
				return false
			}
		}
		return isSafeFilterInvocation("uniq", args)
	case "date":
		for _, d := range dyn {
			if d {
				return false
			}
		}
		return isSafeFilterInvocation("date", args)
	case "sed":
		for _, d := range dyn {
			if d {
				return false
			}
		}
		return selfContainedCode(append([]string{"sed"}, args...))
	case "jq":
		return ambiguousScriptSafeJQ(args, dyn)
	case "git":
		return ambiguousScriptSafeGit(args, dyn)
	default:
		return true
	}
}

func ambiguousScriptSafeCommandLookup(args []string, dyn []bool) bool {
	hasLookupFlag := false
	for i, a := range args {
		if dyn[i] {
			if !hasLookupFlag {
				return false
			}
			continue
		}
		if a == "--" {
			return hasLookupFlag && i+1 < len(args)
		}
		if !strings.HasPrefix(a, "-") {
			return hasLookupFlag
		}
		switch a {
		case "-v", "-V", "-pv", "-pV", "-vp", "-Vp":
			hasLookupFlag = true
		case "-p":
		default:
			return false
		}
	}
	return false
}

func ambiguousScriptSafeFind(args []string, dyn []bool) bool {
	for i, a := range args {
		if dyn[i] {
			return false
		}
		la := strings.ToLower(a)
		switch la {
		case "-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprint0", "-fprintf", "-fls":
			return false
		}
	}
	return true
}

func ambiguousScriptSafeRG(args []string, dyn []bool) bool {
	for i, a := range args {
		if dyn[i] && strings.HasPrefix(a, "-") {
			return false
		}
		if a == "--" {
			break
		}
		if a == "--pre" || strings.HasPrefix(a, "--pre=") || a == "--pre-glob" || strings.HasPrefix(a, "--pre-glob=") {
			return false
		}
	}
	return true
}

func ambiguousScriptSafeJQ(args []string, dyn []bool) bool {
	for i, a := range args {
		if dyn[i] && strings.HasPrefix(a, "-") {
			return false
		}
		if a == "--" {
			break
		}
		if a == "--rawfile" || a == "--slurpfile" || a == "--argfile" || a == "-f" || a == "--from-file" ||
			strings.HasPrefix(a, "--rawfile=") || strings.HasPrefix(a, "--slurpfile=") ||
			strings.HasPrefix(a, "--argfile=") || strings.HasPrefix(a, "--from-file=") {
			return false
		}
		if gwJqUnsafeKeywordRe.MatchString(a) {
			return false
		}
	}
	return true
}

func ambiguousScriptSafeGit(args []string, dyn []bool) bool {
	i := 0
	for i < len(args) {
		if dyn[i] {
			return false
		}
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			break
		}
		switch a {
		case "-C":
			i += 2
			if i > len(args) {
				return false
			}
		case "--no-pager", "--bare":
			i++
		default:
			// Reject -c, --config-env, --exec-path, --git-dir, etc.
			return false
		}
	}
	if i >= len(args) || dyn[i] {
		return false
	}
	sub := args[i]
	rest := args[i+1:]
	restDyn := dyn[i+1:]
	for _, d := range restDyn {
		if d {
			return false
		}
	}
	switch sub {
	case "status", "log", "diff", "show", "rev-parse", "describe", "ls-files", "grep", "ls-tree":
		for _, a := range rest {
			if a == "--output" || strings.HasPrefix(a, "--output=") || a == "-o" || a == "--ext-diff" || a == "--textconv" {
				return false
			}
		}
		return true
	case "branch":
		// Only permit pure read-only query flags with zero positional branch-creation arguments.
		for _, a := range rest {
			if !strings.HasPrefix(a, "-") {
				return false
			}
			switch a {
			case "-a", "--all", "-r", "--remotes", "-v", "-vv", "--verbose", "--list", "--show-current", "--no-color", "--color", "--merged", "--no-merged", "--contains", "--no-contains", "--points-at":
			default:
				if strings.HasPrefix(a, "--color=") || strings.HasPrefix(a, "--format=") || strings.HasPrefix(a, "--sort=") {
					continue
				}
				return false
			}
		}
		return true
	default:
		return false
	}
}
