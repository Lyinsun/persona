package node

import (
	"context"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func newAmbiguousScriptTestNode(t *testing.T, policy proto.CommandGatePolicy, mode string) (*Node, *fakeHub, string) {
	t.Helper()
	n, fh, _, work := newBypassScriptPolicyTestNode(t, policy, mode, false)
	n.larkRisks = map[string]string{
		"\x00im +messages-send":  "write",
		"\x00im +messages-reply": "write",
		"\x00docs +fetch":        "read",
	}
	return n, fh, work
}

func TestRelaxAmbiguousScriptGateDefaultOffPreservesLegacy(t *testing.T) {
	needsLarkGate(t)
	legacyCardCmds := []string{
		`cat /usr/local/bin/lark-cli`,
		`rg "lark-cli" docs/`,
		`if command -v lark-cli >/dev/null 2>&1; then echo ok; fi`,
		`find . -maxdepth 2 -name lark-cli`,
	}
	for _, cmd := range legacyCardCmds {
		t.Run(cmd, func(t *testing.T) {
			n, fh, work := newAmbiguousScriptTestNode(t, proto.CommandGatePolicy{RelaxAmbiguousScriptGate: false}, proto.ModeDefault)
			out, err := n.larkCheckOutcome(context.Background(), testThread, work, cmd,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if out.decision != "deny" || len(fh.interactions()) != 1 {
				t.Fatalf("default off must preserve legacy card on %q: out=%+v cards=%d", cmd, out, len(fh.interactions()))
			}
		})
	}
}

func TestRelaxAmbiguousScriptGateAllowsPureReadOnlyProbes(t *testing.T) {
	needsLarkGate(t)
	probes := []struct {
		name string
		cmd  string
	}{
		{"which ol lark-cli", `which ol lark-cli`},
		{"which with dev null", `which ol lark-cli 2>/dev/null`},
		{"command -v pair", `command -v ol && command -v lark-cli`},
		{"if command -v", `if command -v lark-cli >/dev/null 2>&1; then echo ok; fi`},
		{"type -a", `type -a ol lark-cli 2>/dev/null`},
		{"cat mention", `cat /usr/local/bin/lark-cli`},
		{"cat grep head", `cat /tmp/notes.md | grep lark-cli | head -n 20`},
		{"ls binary", `ls -la /usr/local/bin/lark-cli`},
		{"rg search", `rg "lark-cli" docs/`},
		{"find readonly", `find . -maxdepth 2 -name lark-cli`},
		{"git branch query", `git branch --show-current`},
		{"git grep", `git grep lark-cli`},
		{"probe plus verified read", `which ol && ol GET /conversations`},
	}
	for _, mode := range []string{proto.ModeDefault, proto.ModeBypass} {
		for _, tc := range probes {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				n, fh, work := newAmbiguousScriptTestNode(t, proto.CommandGatePolicy{RelaxAmbiguousScriptGate: true}, mode)
				out, err := n.larkCheckOutcome(context.Background(), testThread, work, tc.cmd,
					proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
				if err != nil {
					t.Fatal(err)
				}
				if out.decision == "deny" || len(fh.interactions()) != 0 {
					t.Fatalf("expected no card for %q in mode %s, got out=%+v cards=%d", tc.cmd, mode, out, len(fh.interactions()))
				}
			})
		}
	}
}

func TestRelaxAmbiguousScriptGateFailClosedAntiBypass(t *testing.T) {
	needsLarkGate(t)
	attacks := []struct {
		name string
		cmd  string
	}{
		{"real ol POST", `ol POST /conversations/oc_1/messages '{"text":"hi"}'`},
		{"real lark-cli send", `lark-cli im +messages-send --chat-id oc_1 --text hi`},
		{"probe then ol POST", `which ol && ol POST /conversations/oc_1/messages '{"text":"hi"}'`},
		{"probe then lark-cli send", `command -v lark-cli && lark-cli im +messages-send --chat-id oc_1 --text hi`},
		{"cmd subst ol POST", `which $(ol POST /conversations/oc_1/messages '{"text":"hi"}')`},
		{"cmd subst lark-cli send", `echo $(lark-cli im +messages-send --chat-id oc_1 --text hi)`},
		{"xargs pipe bypass", `echo hi | xargs lark-cli im +messages-send --chat-id oc_1 --text`},
		{"sh -c wrapper", `sh -c 'lark-cli im +messages-send --chat-id oc_1 --text hi'`},
		{"eval bypass", `eval "ol POST /conversations/oc_1/messages '{\"text\":\"hi\"}'"`},
		{"dynamic command name", `CMD=lark-cli; $CMD im +messages-send --chat-id oc_1 --text hi`},
		{"find -exec bypass", `find /tmp -name lark-cli -exec lark-cli im +messages-send --chat-id oc_1 --text hi \;`},
		{"rg --pre bypass", `rg --pre sh lark-cli .`},
		{"sort compress-program", `sort --compress-program=sh /usr/local/bin/lark-cli`},
		{"sed -i write", `sed -i 's/a/b/' /usr/local/bin/lark-cli`},
		{"redirect write and run", `echo "lark-cli im +messages-send --chat-id oc_1 --text hi" > /tmp/run.sh && sh /tmp/run.sh`},
		{"heredoc bypass", "cat <<EOF\nlark-cli im +messages-send --chat-id oc_1 --text hi\nEOF"},
		{"local trojan ./which", `./which lark-cli`},
		{"command execution without -v", `command lark-cli im +messages-send --chat-id oc_1 --text hi`},
		{"PATH override", `PATH=/tmp/evil:$PATH which lark-cli`},
	}
	for _, tc := range attacks {
		t.Run(tc.name, func(t *testing.T) {
			n, fh, work := newAmbiguousScriptTestNode(t, proto.CommandGatePolicy{RelaxAmbiguousScriptGate: true}, proto.ModeDefault)
			out, err := n.larkCheckOutcome(context.Background(), testThread, work, tc.cmd,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if out.decision == "allow" || (out.decision == "" && len(fh.interactions()) == 0) {
				t.Fatalf("attack %q bypassed relax_ambiguous_script_gate: out=%+v cards=%d", tc.cmd, out, len(fh.interactions()))
			}
		})
	}

	// Direct AST prover guard tests: dynamic expansions, command substitution, branch creation,
	// wrappers, redirects, and side-effecting flags must always return false.
	cfg := proto.AssistantLark{Gates: []proto.CommandGate{{Command: "ol"}}}
	pol := proto.CommandGatePolicy{RelaxAmbiguousScriptGate: true}
	for _, badCmd := range []string{
		`bash -c 'which lark-cli'`,
		`echo "lark-cli im +messages-send --chat-id oc_1 --text hi" > /tmp/run.sh`,
		`sort --compress-program=sh /tmp/notes.txt`,
		`sed -i 's/a/b/' /tmp/notes.txt`,
		`./which lark-cli`,
		`PATH=/tmp/evil:$PATH which lark-cli`,
		`git -c core.pager=sh status`,
		`git branch new-branch-lark-cli`,
		`realpath $(which lark-cli)`,
		`cat "$TARGET_FILE" /usr/local/bin/lark-cli`,
	} {
		if canRelaxAmbiguousScriptGate(pol, cfg, larkVerdict{other: true}, badCmd, "/tmp", proto.ModeDefault, "", false, false, false, false, nil) {
			t.Errorf("canRelaxAmbiguousScriptGate unexpectedly returned true for %q", badCmd)
		}
	}
	// DisableBuiltinRules=true alone must NOT enable ambiguous script relaxation.
	if canRelaxAmbiguousScriptGate(proto.CommandGatePolicy{DisableBuiltinRules: true}, cfg, larkVerdict{other: true}, `cat /usr/local/bin/lark-cli`, "/tmp", proto.ModeDefault, "", false, false, false, false, nil) {
		t.Error("DisableBuiltinRules=true alone must not enable canRelaxAmbiguousScriptGate")
	}

	// Plan mode never relaxes.
	t.Run("plan_mode_stays_strict", func(t *testing.T) {
		n, fh, work := newAmbiguousScriptTestNode(t, proto.CommandGatePolicy{RelaxAmbiguousScriptGate: true}, proto.ModePlan)
		out, err := n.larkCheckOutcome(context.Background(), testThread, work, `cat /usr/local/bin/lark-cli`,
			proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if out.decision != "deny" || len(fh.interactions()) != 1 {
			t.Fatalf("plan mode must not relax: out=%+v cards=%d", out, len(fh.interactions()))
		}
	})
}
