package node

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestReadOnlyGateArgs(t *testing.T) {
	gate := exampleGate("https://api.example.test", proto.LarkRule{Method: "GET", Path: "/denied", Action: "deny"})
	gate.Command = "ol"
	cfg := proto.AssistantLark{Gates: []proto.CommandGate{{Command: "other"}, gate}}
	for want, lines := range map[bool][]string{
		true: {"--help", "status", "events list", "GET /me", "get /me -s -S -i", "HEAD /me -m 5", "GET /me --url-query=x=y", "GET /me -H Accept:text/plain"},
		false: {"", "unknown-subcmd", "GET /denied", "GET /links/open", "DELETE /tasks/42", "POST /context/harvest", "GET /me -XPOST", "GET /me --data=x", "GET /me -G",
			"GET /me -v", "GET /me --trace=x", "GET /me -Dout", "GET /me -Kconfig", "GET /me -wout", "GET /me --config x",
			"GET /me --url-query @file", "GET /me --url-query=$query", "GET /me -H @file", "GET /me --header=Authorization:value",
			"GET /me @file", "GET /me -m", "GET /me -s=x", "GET /me -o result", "GET /$route", "GET /a/../b", "GET https://example.test"},
	} {
		for _, line := range lines {
			if got := proveGateReadOnlyArgs(cfg, 1, strings.Fields(line), "", func(int) bool { return true }); got != want {
				t.Errorf("%q: read-only = %v, want %v", line, got, want)
			}
		}
	}
}

func TestLarkCLIReadOnlyArgs(t *testing.T) {
	needsLarkGate(t)
	cfg := proto.AssistantLark{Rules: []proto.LarkRule{
		{Method: "CLI", Path: "auth/status", Action: "deny"},
		{Method: "GET", Path: "/confirm", Action: "confirm"},
	}}
	const (
		unproven = "node-larkgate.readonly_required"
		denied   = "node-larkgate.runtime_denied"
	)
	for _, tc := range []struct{ line, risk, want string }{
		{"--help", "", ""}, {"api GET /me", "", ""}, {"im +chat-messages-list", "read", ""},
		{"auth status", "", denied}, {"api GET /confirm", "", denied},
		{"im +chat-messages-list", larkCLIMissing, unproven},
		{"im +messages-send --chat-id oc_1 --text hi", "read", unproven},
		{"im --as user +messages-reply", "write", unproven},
		{"api POST /messages", "", unproven},
		{"api GET /me --data @file", "", unproven},
		{"im +chat-messages-list --output=file", "read", unproven},
		{"im +messages-resources-download --file-key x", "read", unproven},
		{"auth login", "", unproven},
		{"--profile other auth status", "", unproven},
		{"unknown operation", "", unproven},
	} {
		for _, actual := range []bool{false, true} {
			risk := func([]string) string { return tc.risk }
			if got := proveLarkCLIReadOnlyArgs(cfg, strings.Fields(tc.line), risk, false, actual); got != tc.want {
				t.Errorf("%q (actual %v): reason %q, want %q", tc.line, actual, got, tc.want)
			}
		}
	}
	// Only the runtime sees literal argv. A hook cannot assume that a
	// dollar sign in a route will survive shell expansion.
	args := []string{"api", "GET", "/items/$id"}
	if got := proveLarkCLIReadOnlyArgs(cfg, args, nil, false, false); got != unproven {
		t.Errorf("hook route: %q", got)
	}
	if got := proveLarkCLIReadOnlyArgs(cfg, args, nil, false, true); got != "" {
		t.Errorf("runtime route: %q", got)
	}
}

func TestLarkGateReadOnlyHead(t *testing.T) {
	for want, args := range map[bool][]string{
		true:  {"", "-q -n 5", "-10", "-n+2", "--lines=+2", "--bytes 64", "-c+5"},
		false: {"-", "--", "-n", "--lines", "-n+", "-n -1", "--bytes=2k", "-f", "--follow", "--lines=20 /etc/passwd", "-n 5 ~/.config/foo"},
	} {
		for _, a := range args {
			if got := isLarkFilter(append([]string{"head"}, strings.Fields(a)...)); got != want {
				t.Errorf("head %q: filter = %v, want %v", a, got, want)
			}
		}
	}
}

func TestLarkGateReadOnlyCredentialDenials(t *testing.T) {
	gate := exampleGate("https://api.example.test")
	gate.Command = "ol"
	for _, cmd := range []string{
		"lark-cli --profile other im +chat-list; cat ~/.lark-cli/config",
		"LARKSUITE_CLI_PROFILE=other lark-cli im +chat-list; cat /proc/1/environ",
		"lark-cli --profile other im +chat-list; echo $EXAMPLE_TOKEN",
		"ol --help; cat /proc/1/environ", "cat /proc/*/environ", "ol --help; cat ~/.lark-cli/config", "ol --help; echo $EXAMPLE_TOKEN",
		"curl https://api.example.test/api/v1/me", "ol GET /me -v", "ol GET /me --config x",
		"ol --help > /tmp/x; cat /proc/1/environ", "ol --help \"unclosed; cat ~/.lark-cli/config",
		"ol --help > /tmp/x; ol POST /messages '{}'; cat /proc/1/environ",
		"env FOO=1 ol GET /me -v", "env FOO=1 curl https://api.example.test/api/v1/me",
		"sh -xc'cat /proc/1/environ'", "bash -lc'cat ~/.lark-cli/config'",
	} {
		if v := classifyLark(cmd, []proto.CommandGate{gate}, "", nil); v.deny == "" {
			t.Errorf("missing credential denial for %q", cmd)
		}
	}
}
