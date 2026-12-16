package node

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// fakeRisk stands in for lark-cli's `--help`: the risk levels of a few commands, "" for the rest.
func fakeRisk(words []string) string {
	if strings.HasPrefix(strings.Join(words, " "), "event consume ") {
		return "read" // lark-cli reads the command off the leading words; the event key is an argument
	}
	switch strings.Join(words, " ") {
	case "im +chat-list", "im +messages-search", "im +chat-messages-list", "docs +fetch", "calendar +agenda", "calendar events get", "event consume":
		return "read"
	case "im +messages-send", "im +messages-reply", "im reactions create":
		return "write"
	case "im messages delete":
		return "high-risk-write"
	case "im messages get":
		return larkCLIMissing // lark-cli 1.0.98's im messages has no get (#10845)
	}
	return ""
}

// What the gate makes of lark-cli: reads run, writes and unknown commands are confirmed on the phone, logging in and
// changing lark-cli's setup are refused (docs/plans/plan-lark-cli.md "Gate").
func TestLarkCLIGate(t *testing.T) {
	needsLarkGate(t)
	for _, tc := range []struct{ cmd, want string }{
		// Reads, by lark-cli's own risk level or because they only print.
		{`lark-cli im +chat-list --types p2p,group --as user --sort active_time`, "allow"},
		{`lark-cli im +messages-search --is-at-me --start 2026-11-01T00:00:00+08:00 --as user | jq '.data.messages[].content'`, "allow"},
		{`timeout 30 lark-cli docs +fetch --doc https://example.com/docx/abc --doc-format markdown`, "allow"},
		{`lark-cli skills read lark-im`, "allow"},
		{`lark-cli schema im.messages.delete`, "allow"},
		{`lark-cli im +messages-send --help`, "allow"},
		{`lark-cli im +messages-send --chat-id oc_x --text hi --dry-run`, "allow"},
		{`lark-cli auth status`, "allow"},
		{`lark-cli whoami`, "allow"},
		{`lark-cli --version`, "allow"},
		{`lark-cli event list`, "allow"},
		{`lark-cli event consume im.message.receive_v1 --max-events 1 --timeout 30s --as bot`, "allow"},
		{`lark-cli api GET /open-apis/calendar/v4/calendars`, "allow"},
		{`/usr/local/bin/lark-cli calendar +agenda`, "allow"},
		{`lark-cli im +messages-send --chat-id oc_x --text hi --dry-run=true`, "allow"},
		{`lark-cli im +messages-send --help=1`, "allow"},
		// A command lark-cli does not have: it only fails with "unknown subcommand".
		{`lark-cli im messages get --params '{"message_id":"om_x"}' --as user`, "allow"},
		// Writes, high-risk writes and commands lark-cli gives no risk for: confirmed.
		{`lark-cli im +messages-send --chat-id oc_x --text "你好"`, "confirm"},
		{`lark-cli im +messages-reply --message-id om_x --markdown '**好**' --reply-in-thread`, "confirm"},
		{`lark-cli im reactions create --params '{"message_id":"om_x"}'`, "confirm"},
		{`lark-cli im messages delete --params '{"message_id":"om_x"}'`, "confirm"},
		{`lark-cli task +create --summary x`, "confirm"},
		{`lark-cli api POST /open-apis/im/v1/messages --data '{"msg_type":"text"}'`, "confirm"},
		{`lark-cli api delete /open-apis/im/v1/messages/om_x`, "confirm"},
		{`lark-cli im +chat-list && lark-cli im +messages-send --chat-id oc_x --text hi`, "confirm"},
		// lark-cli's flags are pflag's: "=false" turns --dry-run and --help off, and a flag written without "=" may take
		// the next word as its value (--text --dry-run sends the text "--dry-run"). Each of these sends for real.
		{`lark-cli im +messages-send --chat-id oc_x --text hi --dry-run=false`, "confirm"},
		{`lark-cli im +messages-send --chat-id oc_x --text hi --dry-run=0`, "confirm"},
		{`lark-cli im +messages-send --chat-id oc_x --text hi --help=false`, "confirm"},
		{`lark-cli im +messages-send --chat-id oc_x --text hi -h=false`, "confirm"},
		{`lark-cli im +messages-send --chat-id oc_x --text --dry-run`, "confirm"},
		{`lark-cli im +messages-send --chat-id oc_x --text --help`, "confirm"},
		// Refused.
		{`lark-cli auth login --domain all`, "deny"},
		{`lark-cli auth logout`, "deny"},
		{`lark-cli config init`, "deny"},
		{`lark-cli profile use other`, "deny"},
		{`lark-cli update`, "deny"},
		{`lark-cli --profile other im +chat-list`, "deny"},
		{`lark-cli im +chat-list --profile=other`, "deny"},
		{`cat ~/.lark-cli/config.json`, "deny"},
		// …nor through its environment variable, which the node sets to the manager's profile (#9123).
		{`LARKSUITE_CLI_PROFILE=other lark-cli im +chat-list`, "deny"},
		{`unset LARKSUITE_CLI_PROFILE; lark-cli im +chat-list`, "deny"},
		{`env -u LARKSUITE_CLI_PROFILE lark-cli im +chat-list`, "deny"},
		{`export LARKSUITE_CLI_PROFILE=other && timeout 30 lark-cli im +chat-list`, "deny"},
		{`: ${LARKSUITE_CLI_PROFILE:=other}; lark-cli im +chat-list`, "deny"},
		{`read LARKSUITE_CLI_PROFILE; lark-cli im +chat-list`, "deny"},
		{`printenv LARKSUITE_CLI_PROFILE; LARKSUITE_CLI_PROFILE=other lark-cli im +chat-list`, "deny"},
		// Reading it changes nothing, so it is not refused: a diagnostic beside a read runs, and printenv (not a filter)
		// goes the way of any other command.
		{`echo "PROFILE=$LARKSUITE_CLI_PROFILE"; lark-cli calendar +agenda --as user`, "allow"},
		{`echo "${LARKSUITE_CLI_PROFILE}" && lark-cli im +chat-list`, "allow"},
		{`printenv LARKSUITE_CLI_PROFILE; lark-cli im +chat-list`, "other"},
		// A read's argument from a file: $(cat file) and $(< file), as $(head file) (#9101).
		{`lark-cli im +chat-messages-list --chat-id "$(cat ids.txt)"`, "allow"},
		{`lark-cli im +chat-messages-list --chat-id "$(< ids.txt)"`, "allow"},
		{`timeout 90 lark-cli im +chat-messages-list --chat-id "$(cat a.txt b.txt)" | jq -r .data`, "allow"},
		{`lark-cli im +chat-messages-list --chat-id "$(head -c 9999 ids.txt)"`, "allow"},
		// …and nothing more: a write with it is still confirmed whole, as with head; writing, running what is read or
		// a cat flag is no file read; a variable set from a file earlier stays unsure.
		{`lark-cli im +messages-send --chat-id "$(cat c.txt)" --text hi`, "other"},
		{`lark-cli im +messages-send --chat-id "$(head -1 c.txt)" --text hi`, "other"},
		{`lark-cli im +chat-messages-list --chat-id "$(< a.txt > b.txt)"`, "other"},
		{`lark-cli im +chat-messages-list --chat-id "$(<ids.txt 2>&1)"`, "other"},
		{`lark-cli im +chat-messages-list --chat-id "$(cat ids.txt | sh)"`, "other"},
		{`lark-cli im +chat-messages-list --chat-id "$(cat -v ids.txt)"`, "other"},
		{`ids=$(cat ids.txt); lark-cli im +chat-messages-list --chat-id "$ids"`, "other"},
		// Other commands and unresolved calls.
		{`lark-cli im +chat-list | python3 -c 'import sys'`, "other"},
		{`lark-cli im +chat-list > ~/chats.json`, "allow"},
		{`FOO=1 lark-cli im +chat-list`, "allow"},
		{`lark-cli "$CMD" +chat-list`, "other"},
		{`lark-cli`, "other"},
	} {
		v := classifyLark(tc.cmd, nil, "", fakeRisk)
		got := cliGateTestAction(v)
		if got != tc.want {
			t.Errorf("%s\n  got %s, want %s (%+v)", tc.cmd, got, tc.want, v)
		}
	}
}

// Without a way to ask lark-cli (no lark.cli in the hub's config), every lark-cli command that is not one of its own
// printing commands or named as a read (#11193) is confirmed.
func TestLarkCLIGateWithoutRisk(t *testing.T) {
	needsLarkGate(t)
	v := classifyLark(`lark-cli im +chat-create --name x`, nil, "", nil)
	if len(v.calls) != 1 || larkDecision(proto.AssistantLark{}, v.calls[0]) != "confirm" {
		t.Fatalf("unknown risk should be confirmed: %+v", v)
	}
	v = classifyLark(`lark-cli im +chat-list`, nil, "", nil)
	if len(v.calls) != 1 || larkDecision(proto.AssistantLark{}, v.calls[0]) != "allow" {
		t.Fatalf("a list shortcut only reads: %+v", v)
	}
	v = classifyLark(`lark-cli skills list`, nil, "", nil)
	if len(v.calls) != 1 || larkDecision(proto.AssistantLark{}, v.calls[0]) != "allow" {
		t.Fatalf("skills list only prints: %+v", v)
	}
}

// hub.json's lark_gate rules decide lark-cli commands before their risk level.
func TestLarkCLIRules(t *testing.T) {
	needsLarkGate(t)
	rules := []proto.LarkRule{
		{Method: "CLI", Path: "/im/+messages-send", Action: "allow"},
		{Method: "CLI", Path: "/docs/**", Action: "deny"},
	}
	for cmd, want := range map[string]string{
		`lark-cli im +messages-send --chat-id oc_x --text hi`: "allow",
		`lark-cli docs +fetch --doc x`:                        "deny",
		`lark-cli im +messages-reply --message-id om_x`:       "confirm",
		`lark-cli im +chat-list`:                              "allow",
	} {
		v := classifyLark(cmd, nil, "", fakeRisk)
		if len(v.calls) != 1 {
			t.Fatalf("%s: %+v", cmd, v)
		}
		if got := larkDecision(proto.AssistantLark{Rules: rules}, v.calls[0]); got != want {
			t.Errorf("%s: got %s, want %s", cmd, got, want)
		}
	}
}

// A command the gate cannot follow that runs lark-cli is confirmed whole, unless every lark-cli call in it reads.
func TestLarkCLIInComplexCommands(t *testing.T) {
	for cmd, write := range map[string]bool{
		`for c in a b; do lark-cli im +messages-send --chat-id "$c" --text hi; done`:                                                                 true,
		`for c in a b; do lark-cli "$CMD" --chat-id "$c"; done`:                                                                                      true,
		`for c in a b; do lark-cli im +chat-list; done`:                                                                                              false,
		`for id in a b c; do lark-cli calendar events get --params "{\"calendar_id\":\"primary\",\"event_id\":\"$id\"}" | jq -r '.' | head -3; done`: false,
		`lark-cli im +messages-send --chat-id oc_x --text hi | python3 -c 'print(1)'`:                                                                true,
		`lark-cli im +chat-list | python3 -c 'print(1)'`:                                                                                             false,
		`for m in om_a om_b; do lark-cli im messages get --params "{\"message_id\":\"$m\"}"; done`:                                                   false,
		`lark-cli im messages get --params '{"message_id":"om_x"}' | python3 -c 'print(1)'`:                                                          false,
	} {
		v := classifyLark(cmd, nil, "", fakeRisk)
		if !v.other {
			t.Fatalf("%s: the gate should not decide it alone: %+v", cmd, v)
		}
		got := v.cliWrite || v.unparsed && larkCLIRe.MatchString(cmd)
		if got != write {
			t.Errorf("%s: confirm whole = %v, want %v", cmd, got, write)
		}
	}
}

// The phone card shows what the write does and the command as typed.
func TestLarkCLISummary(t *testing.T) {
	needsLarkGate(t)
	v := classifyLark(`lark-cli im +messages-send --chat-id oc_x --text "下午三点开会" && lark-cli im messages delete --params '{"message_id":"om_x"}' && lark-cli wiki +move --node x && lark-cli im +messages-reply --as bot --message-id om_y --text 收到`, nil, "", fakeRisk)
	s := larkSummary(nil, v.calls)
	for _, want := range []string{"以你的身份在飞书上发消息\nlark-cli im +messages-send --chat-id oc_x --text 下午三点开会",
		"撤回消息（lark-cli 标为高风险）", "写文档（lark-cli 没给出风险等级）\nlark-cli wiki +move --node x",
		"以机器人身份在飞书上回复消息\nlark-cli im +messages-reply --as bot --message-id om_y --text 收到"} {
		if !strings.Contains(s, want) {
			t.Errorf("summary misses %q:\n%s", want, s)
		}
	}
}

// The risk level comes from the command's --help, asked once per command; the binary is the configured one, with the
// configured profile, and the assistant gets a wrapper doing the same.
func TestLarkCLIRiskAndWrapper(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	bin := filepath.Join(dir, "lark-cli")
	script := "#!/bin/sh\necho \"$@\" >> " + shellQuote(calls) + "\n" +
		"case \"$*\" in *+messages-send*) echo 'Risk: write' ;; *+chat-list*) echo '  Risk: read' ;; *) echo 'no risk here' ;; esac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	n := &Node{dir: t.TempDir(), logger: log.New(io.Discard, "", 0)}
	cfg := proto.AssistantLark{CLI: &proto.LarkCLI{Bin: bin, Profile: "work"}}
	risk := n.larkCLIRisk(cfg)
	for range 2 {
		if r := risk([]string{"im", "+chat-list"}); r != "read" {
			t.Fatalf("chat-list: %q", r)
		}
	}
	if r := risk([]string{"im", "+messages-send"}); r != "write" {
		t.Fatalf("messages-send: %q", r)
	}
	if r := risk([]string{"wiki", "+move"}); r != "" {
		t.Fatalf("no risk line: %q", r)
	}
	b, _ := os.ReadFile(calls)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 || lines[0] != "--profile work im +chat-list --help" {
		t.Fatalf("lark-cli asked %d times (cached?): %q", len(lines), lines)
	}

	wrapper := filepath.Join(n.dir, "lark-cli")
	n.writeLarkCLIWrapper(n.dir, cfg.CLI)
	w, err := os.ReadFile(wrapper)
	if err != nil || !strings.Contains(string(w), "exec "+bin+" --profile work \"$@\"") {
		t.Fatalf("wrapper: %v\n%s", err, w)
	}
	n.writeLarkCLIWrapper(n.dir, nil)
	if _, err := os.Stat(wrapper); !os.IsNotExist(err) {
		t.Fatalf("wrapper without lark.cli: %v", err)
	}
}

// With lark.cli in the hub's config the assistant gets lark-cli on its PATH; without it, none.
func TestAssistantLarkEnvLarkCLI(t *testing.T) {
	t.Setenv("PERSONA_SKILLS_DIR", t.TempDir())
	bin := filepath.Join(t.TempDir(), "lark-cli")
	_ = os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
	n := &Node{dir: t.TempDir(), logger: log.New(io.Discard, "", 0)}
	n.setPolicy(proto.AssistantLark{CLI: &proto.LarkCLI{Bin: bin}}, time.Now())
	cwd := t.TempDir()
	vars, _ := n.assistantLarkEnv(cwd, "")
	env := strings.Join(vars, "\n")
	if strings.Contains(env, "_TOKEN=") {
		t.Fatal("lark-cli only: no gated command's token")
	}
	if _, err := os.Stat(filepath.Join(n.assistantBin(cwd), "lark-cli")); err != nil {
		t.Fatalf("no lark-cli wrapper: %v", err)
	}
}

// The risk levels the gate relies on, read off the real lark-cli: PERSONA_LIVE_LARK_CLI=1 (lark-cli on the login
// shell's PATH, or its path in PERSONA_LARK_CLI). Reads nothing from Feishu: only --help.
func TestLarkCLIRiskLive(t *testing.T) {
	if os.Getenv("PERSONA_LIVE_LARK_CLI") == "" {
		t.Skip("set PERSONA_LIVE_LARK_CLI=1 to ask the real lark-cli")
	}
	n := &Node{dir: t.TempDir(), logger: log.New(io.Discard, "", 0)}
	risk := n.larkCLIRisk(proto.AssistantLark{CLI: &proto.LarkCLI{Bin: os.Getenv("PERSONA_LARK_CLI")}})
	for cmd, want := range map[string]string{
		"im +chat-list": "read", "im +messages-search": "read", "docs +fetch": "read", "calendar +agenda": "read",
		"im +messages-send": "write", "im +messages-reply": "write", "im messages delete": "high-risk-write",
		"im messages get": larkCLIMissing, // no such method in lark-cli 1.0.98 (#10845)
	} {
		if got := risk(strings.Fields(cmd)); got != want {
			t.Errorf("%s: lark-cli says %q, the gate expects %q", cmd, got, want)
		}
	}
}

// With lark.cli.profile set, the assistant's process gets LARKSUITE_CLI_PROFILE beside the wrapper: Claude Code's Bash
// runs through the user's shell snapshot, whose PATH may find another lark-cli first, and lark-cli reads the variable
// as --profile (#9123). Without a profile, nothing is set.
func TestAssistantEnvNamesTheLarkCLIProfile(t *testing.T) {
	t.Setenv("PERSONA_SKILLS_DIR", t.TempDir())
	bin := filepath.Join(t.TempDir(), "lark-cli")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"work", ""} {
		n := &Node{dir: t.TempDir(), logger: log.New(io.Discard, "", 0)}
		n.setPolicy(proto.AssistantLark{CLI: &proto.LarkCLI{Bin: bin, Profile: profile}}, time.Now())
		env, release := n.assistantLarkEnv(t.TempDir(), "")
		release()
		n.gates().close()
		got, ok := envOf(env, larkProfileEnvName)
		if profile != "" && got != profile || profile == "" && ok {
			t.Fatalf("profile %q: %s=%q (set %v)", profile, larkProfileEnvName, got, ok)
		}
	}
}

// TestParseLoginPATH: only the marked line counts, the last one, and only its absolute directories. A shell that
// printed no marked line is asked again later (nil), while a PATH of no directories is an answer.
func TestParseLoginPATH(t *testing.T) {
	for _, tc := range []struct{ name, out, want string }{
		{"greeting before it", "welcome back\n__PERSONA_LOGIN_PATH__/usr/bin:/opt/tools/node/bin\n", "/usr/bin:/opt/tools/node/bin"},
		{"the last line wins", "__PERSONA_LOGIN_PATH__/usr/bin\n__PERSONA_LOGIN_PATH__/opt/bin\n", "/opt/bin"},
		{"relative and empty entries dropped", "__PERSONA_LOGIN_PATH__/usr/bin:relative::bin\n", "/usr/bin"},
		{"an empty PATH is an answer", "__PERSONA_LOGIN_PATH__\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(parseLoginPATH([]byte(tc.out)), ":"); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	if got := parseLoginPATH([]byte("no marker here\n")); got != nil {
		t.Fatalf("no marked line: %q", got)
	}
}

func cliGateTestAction(v larkVerdict) string {
	switch {
	case v.deny != "":
		return "deny"
	case v.other:
		return "other"
	}
	got := "allow"
	for _, c := range v.calls {
		if larkDecision(proto.AssistantLark{}, c) == "confirm" {
			got = "confirm"
		}
	}
	if got == "allow" && v.unsure {
		return "other"
	}
	return got
}

func TestLarkCLIUnambiguousBoolFlags(t *testing.T) {
	needsLarkGate(t)
	// 1. flagOn recognizes unambiguous boolean flags before --dry-run / --help, while unknown/ambiguous flags stay fail-closed.
	for _, tc := range []struct{ cmd, want string }{
		{`lark-cli im +messages-send --chat-id oc_x --text hi --quiet --dry-run`, "allow"},
		{`lark-cli im +messages-send --chat-id oc_x --text hi --raw --dry-run`, "allow"},
		{`lark-cli im +messages-send --chat-id oc_x --text hi --quiet --help`, "allow"},
		{`lark-cli im +messages-send --chat-id oc_x --text hi --future-flag --dry-run`, "confirm"},
		{`lark-cli im +messages-send --chat-id oc_x --text hi --json --dry-run`, "confirm"},
		{`lark-cli im +messages-send --chat-id oc_x --text --dry-run`, "confirm"},
	} {
		v := classifyLark(tc.cmd, nil, "", fakeRisk)
		if got := cliGateTestAction(v); got != tc.want {
			t.Errorf("%s: got %q, want %q (verdict=%+v)", tc.cmd, got, tc.want, v)
		}
	}

	// 2. flagValue preserves --data / --params alongside unambiguous boolean flags and trailing flags, while keeping unknown/ambiguous-before-flag fail-closed.
	for _, tc := range []struct {
		name, cmd, wantBody, wantQuery string
	}{
		{"trailing raw", `lark-cli api POST /open-apis/docs/v1/x --data '{"status":"draft"}' --raw`, `{"status":"draft"}`, ""},
		{"leading raw", `lark-cli api POST /open-apis/docs/v1/x --raw --data '{"status":"draft"}'`, `{"status":"draft"}`, ""},
		{"trailing quiet on params", `lark-cli api POST /open-apis/docs/v1/x --params '{"page_size":10}' --quiet`, "", `{"page_size":10}`},
		{"trailing ambiguous json", `lark-cli api POST /open-apis/docs/v1/x --data '{"status":"draft"}' --json`, `{"status":"draft"}`, ""},
	} {
		v := classifyLark(tc.cmd, nil, "", fakeRisk)
		if len(v.calls) != 1 || v.calls[0].Body != tc.wantBody || v.calls[0].Query != tc.wantQuery {
			t.Errorf("%s: calls=%+v, want body=%q query=%q", tc.name, v.calls, tc.wantBody, tc.wantQuery)
		}
	}
	if got := flagValue([]string{"--as", "bot", "--future-flag", "--as", "user"}, "--as"); got != "" {
		t.Errorf("unknown flag before --as: got %q, want empty", got)
	}
	if got := flagValue([]string{"--as", "bot", "--json", "--as", "user"}, "--as"); got != "" {
		t.Errorf("ambiguous --json before --as: got %q, want empty", got)
	}

	// 3. larkLoopCLIArgs recognizes unambiguous boolean flags before valued flags in file-read loops.
	for _, tc := range []struct {
		cmd  string
		want bool
	}{
		{`for id in $(cat ids.txt); do lark-cli docs +fetch --raw --doc "$id"; done`, true},
		{`for q in $(cat queries.txt); do lark-cli im +messages-search --only-unread --query "$q"; done`, true},
		{`for id in $(cat ids.txt); do lark-cli docs +fetch --plain-text --doc "$id"; done`, true},
		{`for id in $(cat ids.txt); do lark-cli docs +fetch --future-flag --doc "$id"; done`, false},
	} {
		if got := larkFileReadLoops(tc.cmd, fakeRisk); got != tc.want {
			t.Errorf("larkFileReadLoops(%s): got %v, want %v", tc.cmd, got, tc.want)
		}
		v := classifyLarkRelaxed(tc.cmd, nil, "", fakeRisk, nil, true)
		allowed := v.deny == "" && !v.unsure && !v.unknown && !v.dynamic && !v.cliWrite
		if allowed != tc.want {
			t.Errorf("classifyLarkRelaxed(%s): allowed=%v, want %v (verdict=%+v)", tc.cmd, allowed, tc.want, v)
		}
	}
}

func TestLarkCLIUnambiguousValueFlagsDashValues(t *testing.T) {
	needsLarkGate(t)

	// 1. flagOn consumes dash-prefixed values of unambiguous value flags without losing --dry-run / --help.
	for _, tc := range []struct{ cmd, want string }{
		{`lark-cli im +messages-send --chat-id oc_x --text "- item 1" --dry-run`, "allow"},
		{`lark-cli im +messages-send --dry-run --chat-id oc_x --text "- item 1"`, "allow"},
		{`lark-cli docs +update --doc-id d1 --markdown "---" --dry-run`, "allow"},
		{`lark-cli im +messages-send --chat-id oc_x --text "- item 1" --help`, "allow"},
		{`lark-cli im +messages-send --chat-id oc_x --text --dry-run`, "confirm"},
		{`lark-cli im +messages-send --chat-id oc_x --text hi --future-flag --dry-run`, "confirm"},
		{`lark-cli im +messages-send --chat-id oc_x --text hi --json --dry-run`, "confirm"},
	} {
		v := classifyLark(tc.cmd, nil, "", fakeRisk)
		if got := cliGateTestAction(v); got != tc.want {
			t.Errorf("%s: got %q, want %q (verdict=%+v)", tc.cmd, got, tc.want, v)
		}
	}

	// 2. flagValue consumes dash-prefixed values of unambiguous value flags while keeping unknown/ambiguous flags fail-closed.
	if got := flagValue([]string{"--as", "bot", "--text", "- item 1"}, "--as"); got != "bot" {
		t.Errorf("dash-prefixed --text after --as: got %q, want bot", got)
	}
	if got := flagValue([]string{"--text", "- item 1", "--data", `{"ok":true}`}, "--data"); got != `{"ok":true}` {
		t.Errorf("dash-prefixed --text before --data: got %q, want {\"ok\":true}", got)
	}
	if got := flagValue([]string{"--text", "--data", `{"ok":true}`}, "--data"); got != "" {
		t.Errorf("--data consumed as --text value: got %q, want empty", got)
	}
	if got := flagValue([]string{"--as", "bot", "--future-flag", "--as", "user"}, "--as"); got != "" {
		t.Errorf("unknown flag before --as: got %q, want empty", got)
	}

	// 3. --profile denial applies to actual --profile flags, not values of unambiguous value flags or args after "--".
	for _, tc := range []struct{ cmd, want string }{
		{`lark-cli im +messages-search --query "--profile"`, "allow"},
		{`lark-cli im +messages-search --query "--profile=dev"`, "allow"},
		{`lark-cli im +messages-search -- --profile`, "allow"},
		{`lark-cli im +messages-send --chat-id oc_x --text "--profile=dev"`, "confirm"},
		{`lark-cli --profile other im +chat-list`, "deny"},
		{`lark-cli im +chat-list --profile=other`, "deny"},
		{`lark-cli im +chat-list --future-flag --profile other`, "deny"},
		{`lark-cli im +chat-list --json --profile other`, "deny"},
		{`lark-cli im +chat-list --future-flag -- --profile other`, "deny"},
	} {
		v := classifyLark(tc.cmd, nil, "", fakeRisk)
		if got := cliGateTestAction(v); got != tc.want {
			t.Errorf("%s: got %q, want %q (verdict=%+v)", tc.cmd, got, tc.want, v)
		}
	}
}
