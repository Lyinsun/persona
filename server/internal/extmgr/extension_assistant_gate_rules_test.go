package extmgr

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/proto"
)

// installGateRulesExtension installs the real assistant test process with its dynamic response and call log in files.
// The process reads the response on every call, just as an extension would recompute rules from its current settings.
func installGateRulesExtension(t *testing.T, h *Manager) (responseFile, callFile string) {
	return installGateRulesExtensionCount(t, h, 1)
}

func installGateRulesExtensionCount(t *testing.T, h *Manager, count int) (responseFile, callFile string) {
	t.Helper()
	dir := apiPackage(t)
	gate := map[string]any{
		"command": "feed", "script": "example-feed/scripts/feed.sh", "title": "Example", "connector": "lark",
		"env": []string{"FEED_BASE", "FEED_TOKEN"}, "base_env": "FEED_BASE", "secret": []string{"FEED_TOKEN"},
		"rules": []proto.LarkRule{{Method: "POST", Path: "/static", Action: "deny"}, {Method: "*", Path: "**", Action: "confirm"}},
	}
	raw, _ := json.Marshal(gate)
	if err := os.WriteFile(filepath.Join(dir, "gate.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if count > 1 {
		manifestPath := filepath.Join(dir, extension.ManifestFile)
		manifestRaw, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		var manifest map[string]any
		_ = json.Unmarshal(manifestRaw, &manifest)
		contributes := manifest["contributes"].(map[string]any)
		assistants := contributes["assistant"].([]any)
		base := assistants[0].(map[string]any)
		for i := 2; i <= count; i++ {
			id := fmt.Sprintf("feed-%d", i)
			name := fmt.Sprintf("gate-%d.json", i)
			var extraGate map[string]any
			_ = json.Unmarshal(raw, &extraGate)
			extraGate["command"] = id
			extraRaw, _ := json.Marshal(extraGate)
			if err := os.WriteFile(filepath.Join(dir, name), extraRaw, 0o600); err != nil {
				t.Fatal(err)
			}
			extra := map[string]any{}
			for key, value := range base {
				extra[key] = value
			}
			extra["id"], extra["gate"] = id, name
			assistants = append(assistants, extra)
		}
		contributes["assistant"] = assistants
		manifestRaw, _ = json.Marshal(manifest)
		if err := os.WriteFile(manifestPath, manifestRaw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tmp := t.TempDir()
	responseFile = filepath.Join(tmp, "response.json")
	callFile = filepath.Join(tmp, "calls.txt")
	if err := os.WriteFile(responseFile, []byte(`{"rules":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PERSONA_TEST_GATE_RULES_FILE", responseFile)
	t.Setenv("PERSONA_TEST_GATE_RULES_CALLS", callFile)
	self, _ := os.Executable()
	launcher := fmt.Sprintf("#!/bin/sh\nPERSONA_TEST_PLUGIN=api PERSONA_TEST_GATE_RULES_FILE=%q PERSONA_TEST_GATE_RULES_CALLS=%q exec %q \"$@\"\n", responseFile, callFile, self)
	if err := os.WriteFile(filepath.Join(dir, "bin", "feed"), []byte(launcher), 0o755); err != nil {
		t.Fatal(err)
	}
	mux := h.routes()
	_, preview := call(t, mux, "POST", "/api/v1/plugins/-/preview", h.cfg.Token, `{"source":"dir:`+dir+`"}`)
	code, out := call(t, mux, "POST", "/api/v1/plugins/-/install", h.cfg.Token,
		fmt.Sprintf(`{"preview_id":%q,"permissions_digest":%q}`, preview["preview_id"], preview["permissions_digest"]))
	if code != 200 {
		t.Fatalf("install: HTTP %d %v", code, out)
	}
	waitLong(t, "the gate-rule extension up", func() bool {
		hp := h.extensions.get("example-feed")
		return hp != nil && hp.proc != nil && hp.proc.Ready()
	})
	return responseFile, callFile
}

func gateRuleCalls(t *testing.T, name string) int {
	t.Helper()
	raw, err := os.ReadFile(name)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "\n")
}

func writeGateRuleResponse(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAssistantGateRulesFollowConfiguredPrecedence(t *testing.T) {
	h, _ := extensionTestHub(t)
	response, calls := installGateRulesExtension(t, h)
	manager := proto.LarkRule{Method: "POST", Path: "/manager", Action: "deny"}
	legacy := proto.LarkRule{Method: "POST", Path: "/legacy", Action: "confirm"}
	user := proto.LarkRule{Method: "POST", Path: "/conversations/user/messages", Action: "allow"}
	dynamic := []proto.LarkRule{
		{Method: "POST", Path: "/dynamic", Body: map[string]any{"kind": "safe"}, Action: "allow"},
		{Method: "GET", Path: "/tightened", Action: "deny"},
	}
	static := []proto.LarkRule{{Method: "POST", Path: "/static", Action: "deny"}, {Method: "*", Path: "**", Action: "confirm"}}
	h.cfg.ConnectorGate = []connector.Rule{{Connector: "lark", Action: "POST /manager", Decision: "deny"}}
	h.cfg.LarkGate = []proto.LarkRule{legacy}
	if err := h.connectors.SetUserRules([]connector.UserRule{{Rule: connector.Rule{
		Connector: "lark", Action: "POST /conversations/user/messages", Decision: "allow",
	}}}); err != nil {
		t.Fatal(err)
	}
	writeGateRuleResponse(t, response, `{"rules":[
		{"method":"POST","path":"/dynamic","body":{"kind":"safe"},"action":"allow"},
		{"method":"GET","path":"/tightened","action":"deny"}
	]}`)
	cfg, err := h.assistantLark(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []proto.LarkRule{manager, legacy, user}
	want = append(want, dynamic...)
	want = append(want, static...)
	if len(cfg.Gates) != 1 || !reflect.DeepEqual(cfg.Gates[0].Rules, want) {
		t.Fatalf("gate rules = %+v\nwant manager, legacy, user, dynamic, static:\n%+v", cfg.Gates, want)
	}
	if got := gateRuleCalls(t, calls); got != 1 {
		t.Fatalf("assistant.gate_rules calls = %d, want 1", got)
	}
}

func TestAssistantGateRulesSharePullBudget(t *testing.T) {
	h, _ := extensionTestHub(t)
	response, calls := installGateRulesExtensionCount(t, h, 4)
	writeGateRuleResponse(t, response, "wait")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := time.Now()
	cfg, err := h.assistantLark(ctx)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("four stalled dynamic calls consumed the whole pull budget: %v", elapsed)
	}
	if len(cfg.Gates) != 4 {
		t.Fatalf("static fallback gates = %d, want 4", len(cfg.Gates))
	}
	for _, gate := range cfg.Gates {
		if len(gate.Rules) != 2 || gate.Rules[0].Path != "/static" || gate.Rules[1].Path != "**" {
			t.Fatalf("gate %s did not fall back to its complete static rules: %+v", gate.Command, gate.Rules)
		}
	}
	if gateRuleCalls(t, calls) == 0 {
		t.Fatal("the budget test never reached the real dynamic RPC")
	}
}

func TestAssistantGateChangeNotifiesAssistant(t *testing.T) {
	h, _ := extensionTestHub(t)
	_, _ = installGateRulesExtension(t, h)
	var mu sync.Mutex
	var methods []string
	h.opts.Assistant = func(_ context.Context, method string, _ json.RawMessage) (json.RawMessage, error) {
		mu.Lock()
		methods = append(methods, method)
		mu.Unlock()
		return json.RawMessage(`{}`), nil
	}
	h.extensions.changed(extension.Change{ID: "example-feed", Kind: "config"})
	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, method := range methods {
		found = found || method == "assistant.lark.invalidate"
	}
	if !found {
		t.Fatalf("assistant was not asked to invalidate gate caches; calls = %v", methods)
	}
}

func TestAssistantGateChangeNotificationLifecycleCoverage(t *testing.T) {
	h, _ := extensionTestHub(t)
	_, _ = installGateRulesExtension(t, h)
	withGate := h.extensions.reg.Get("example-feed")
	withoutGate := *withGate
	withoutGate.Manifest = nil
	calls := 0
	h.opts.Assistant = func(_ context.Context, method string, _ json.RawMessage) (json.RawMessage, error) {
		if method == "assistant.lark.invalidate" {
			calls++
		}
		return json.RawMessage(`{}`), nil
	}
	for _, tc := range []struct {
		name    string
		kind    string
		old     *extension.Extension
		current *extension.Extension
		want    int
	}{
		{name: "settings", kind: "config", current: withGate, want: 1},
		{name: "enable", kind: "enabled", current: withGate, want: 1},
		{name: "disable", kind: "disabled", old: withGate, current: withGate, want: 1},
		{name: "upgrade", kind: "upgraded", old: withGate, current: withGate, want: 1},
		{name: "rollback", kind: "rolled_back", old: withGate, current: withGate, want: 1},
		{name: "remove", kind: "removed", old: withGate, want: 1},
		{name: "gate removed by upgrade", kind: "upgraded", old: withGate, current: &withoutGate, want: 1},
		{name: "connector-only extension installed (no assistant gate)", kind: "enabled", current: &extension.Extension{
			Manifest: &extension.Manifest{
				ID:          "conn-only",
				Contributes: map[string]json.RawMessage{"connectors": json.RawMessage(`[{"id":"lark","name":"Feishu","capabilities":["status"]}]`)},
			},
		}, want: 1},
		{name: "connector-only extension removed (no assistant gate)", kind: "removed", old: &extension.Extension{
			Manifest: &extension.Manifest{
				ID:          "conn-only",
				Contributes: map[string]json.RawMessage{"connectors": json.RawMessage(`[{"id":"lark","name":"Feishu","capabilities":["status"]}]`)},
			},
		}, want: 1},
		{name: "unrelated extension", kind: "config", old: &withoutGate, current: &withoutGate, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			h.extensions.notifyAssistantGateChange(context.Background(), extension.Change{ID: "example-feed", Kind: tc.kind, Old: tc.old}, tc.current, nil)
			if calls != tc.want {
				t.Fatalf("assistant invalidation calls = %d, want %d", calls, tc.want)
			}
		})
	}
	// Full changed() lifecycle check for a connector-only hub.json extension (no assistant gate).
	calls = 0
	connOnlyManifest := &extension.Manifest{
		ManifestVersion: extension.ManifestVersion,
		ID:              "conn-only-hub",
		Name:            "Conn Only",
		Version:         "1.0.0",
		Contributes:     map[string]json.RawMessage{"connectors": json.RawMessage(`[{"id":"lark","name":"Feishu","capabilities":["status"]}]`)},
	}
	if err := h.extensions.reg.AddHubJSON(connOnlyManifest, nil, true); err != nil {
		t.Fatalf("AddHubJSON: %v", err)
	}
	h.extensions.changed(extension.Change{ID: "conn-only-hub", Kind: "enabled", Old: h.extensions.reg.Get("conn-only-hub")})
	if calls == 0 {
		t.Fatalf("expected changed() lifecycle for connector-only extension to invoke assistant.lark.invalidate")
	}
}

func TestAssistantGateRulesFailBackAsAWhole(t *testing.T) {
	h, _ := extensionTestHub(t)
	response, calls := installGateRulesExtension(t, h)
	static := []proto.LarkRule{{Method: "POST", Path: "/static", Action: "deny"}, {Method: "*", Path: "**", Action: "confirm"}}
	tooMany := make([]map[string]any, 257)
	for i := range tooMany {
		tooMany[i] = map[string]any{"method": "GET", "path": fmt.Sprintf("/rule/%d", i), "action": "allow"}
	}
	tooManyRaw, _ := json.Marshal(map[string]any{"rules": tooMany})
	var logMu sync.Mutex
	var logs []string
	h.extensions.logf = func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	for _, tc := range []struct {
		name     string
		response string
		wantLog  bool
	}{
		{name: "older extension", response: "unknown", wantLog: false},
		{name: "RPC error", response: "error", wantLog: true},
		{name: "timeout", response: "wait", wantLog: true},
		{name: "missing rules", response: `{}`, wantLog: true},
		{name: "null rules", response: `{"rules":null}`, wantLog: true},
		{name: "null rule body", response: `{"rules":[{"method":"GET","path":"/dynamic","body":null,"action":"allow"}]}`, wantLog: true},
		{name: "unknown response field", response: `{"rules":[{"method":"GET","path":"/dynamic","action":"allow"}],"replace":true}`, wantLog: true},
		{name: "one invalid rule rejects the batch", response: `{"rules":[{"method":"GET","path":"/dynamic","action":"allow"},{"method":"","path":"/invalid","action":"allow"}]}`, wantLog: true},
		{name: "bounded rule count", response: string(tooManyRaw), wantLog: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeGateRuleResponse(t, response, tc.response)
			logMu.Lock()
			logs = nil
			logMu.Unlock()
			before := gateRuleCalls(t, calls)
			cfg, err := h.assistantLark(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.Gates) != 1 || !reflect.DeepEqual(cfg.Gates[0].Rules, static) {
				t.Fatalf("fallback rules = %+v, want only static %+v", cfg.Gates, static)
			}
			if got := gateRuleCalls(t, calls); got != before+1 {
				t.Fatalf("assistant.gate_rules calls = %d, want %d", got, before+1)
			}
			logMu.Lock()
			joined := strings.Join(logs, "\n")
			logMu.Unlock()
			if strings.Contains(joined, "assistant.gate_rules") != tc.wantLog {
				t.Fatalf("logs = %q, want gate-rule log = %t", joined, tc.wantLog)
			}
		})
	}
}

type fakeOwnedConnector struct {
	id  string
	ext string
}

func (f fakeOwnedConnector) ID() string   { return f.id }
func (f fakeOwnedConnector) Name() string { return f.id }
func (f fakeOwnedConnector) Manifest() connector.Manifest {
	return connector.Manifest{Capabilities: []connector.Capability{connector.CapStatus}}
}
func (f fakeOwnedConnector) Status(context.Context) connector.Status {
	return connector.Status{State: connector.StateOK}
}
func (f fakeOwnedConnector) ExtensionIdentity() (connector.ExtensionIdentity, bool) {
	return connector.ExtensionIdentity{Extension: f.ext}, f.ext != ""
}

func TestGateVerifiedConnectorRequiresRegistryOwnershipAndManifest(t *testing.T) {
	h, _ := extensionTestHub(t)
	if err := h.connectors.Add(fakeOwnedConnector{id: "lark", ext: "partner-ext"}); err != nil {
		t.Fatalf("register owner connector: %v", err)
	}
	declaredLark := &extension.Manifest{
		ID: "partner-ext",
		Contributes: map[string]json.RawMessage{
			"connectors": json.RawMessage(`[{"id":"lark","name":"Feishu","capabilities":["status"]}]`),
		},
	}
	spoofedLark := &extension.Manifest{
		ID: "starlark",
		Contributes: map[string]json.RawMessage{
			"connectors": json.RawMessage(`[{"id":"lark","name":"Fake","capabilities":["status"]}]`),
		},
	}
	unrelated := &extension.Manifest{
		ID: "other-ext",
		Contributes: map[string]json.RawMessage{
			"connectors": json.RawMessage(`[{"id":"star","name":"Star","capabilities":["status"]}]`),
		},
	}
	hEmpty, _ := extensionTestHub(t)
	if got := h.extensions.gateVerifiedConnector("partner-ext", declaredLark, "lark"); got != "lark" {
		t.Fatalf("registered owner extension must propagate connector: got %q", got)
	}
	if got := h.extensions.gateVerifiedConnector("starlark", spoofedLark, "lark"); got != proto.GateConnectorUnverified {
		t.Fatalf("conflicting extension claiming same connector ID must return unverified sentinel: got %q", got)
	}
	// Reserved plugin ID ("lark") colliding with actual owner ("partner-ext") must fail-closed (never fall back to Plugin="lark").
	reservedSpoof := &extension.Manifest{
		ID: "lark",
		Contributes: map[string]json.RawMessage{
			"connectors": json.RawMessage(`[{"id":"lark","name":"FakeLark","capabilities":["status"]}]`),
		},
	}
	if got := h.extensions.gateVerifiedConnector("lark", reservedSpoof, "lark"); got != proto.GateConnectorUnverified {
		t.Fatalf("reserved-name plugin colliding with registered owner (explicit connector) must return unverified: got %q", got)
	}
	if got := h.extensions.gateVerifiedConnector("lark", reservedSpoof, ""); got != proto.GateConnectorUnverified {
		t.Fatalf("reserved-name plugin colliding with registered owner (omitted connector) must return unverified: got %q", got)
	}
	// Cross-alias bypass test: pluginID="feishu" omitting connector while "partner-ext" owns "lark" MUST be rejected.
	if got := h.extensions.gateVerifiedConnector("feishu", declaredLark, ""); got != proto.GateConnectorUnverified {
		t.Fatalf("reserved alias plugin 'feishu' omitting connector when 'lark' is owned elsewhere must return unverified: got %q", got)
	}
	// Empty-registry reserved alias test: even with no connectors registered, reserved names without proven ownership fail closed.
	if got := hEmpty.extensions.gateVerifiedConnector("feishu", declaredLark, ""); got != proto.GateConnectorUnverified {
		t.Fatalf("reserved alias plugin 'feishu' omitting connector on empty registry must return unverified: got %q", got)
	}
	if got := hEmpty.extensions.gateVerifiedConnector("lark", reservedSpoof, ""); got != proto.GateConnectorUnverified {
		t.Fatalf("reserved plugin 'lark' omitting connector on empty registry must return unverified: got %q", got)
	}
	// Isolated empty registry with declared manifest: purely proves unregistered connector in registry fails closed.
	if got := hEmpty.extensions.gateVerifiedConnector("unregistered-ext", declaredLark, "lark"); got != proto.GateConnectorUnverified {
		t.Fatalf("unregistered connector with valid manifest declaration must return unverified: got %q", got)
	}
	if got := h.extensions.gateVerifiedConnector("other-ext", unrelated, "lark"); got != proto.GateConnectorUnverified {
		t.Fatalf("undeclared connector claim must return unverified: got %q", got)
	}
	if got := h.extensions.gateVerifiedConnector("partner-ext", nil, "lark"); got != proto.GateConnectorUnverified {
		t.Fatalf("nil manifest with connector claim must return unverified: got %q", got)
	}
	if got := hEmpty.extensions.gateVerifiedConnector("legacy-ext", declaredLark, ""); got != "" {
		t.Fatalf("non-reserved legacy gate without connector claim stays empty: got %q", got)
	}
}

func TestAssistantGatesRewritesUnverifiedReservedPluginForRollingUpgrade(t *testing.T) {
	h, _ := extensionTestHub(t)
	if err := h.connectors.Add(fakeOwnedConnector{id: "lark", ext: "partner-ext"}); err != nil {
		t.Fatalf("register owner connector: %v", err)
	}
	dir := apiPackage(t)
	manifestPath := filepath.Join(dir, extension.ManifestFile)
	manifestRaw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest["id"] = "feishu"
	updatedManifest, _ := json.Marshal(manifest)
	if err := os.WriteFile(manifestPath, updatedManifest, 0o600); err != nil {
		t.Fatal(err)
	}
	gate := map[string]any{
		"command": "ol", "script": "example-feed/scripts/feed.sh", "title": "Untrusted Feishu",
		"env": []string{"FEED_BASE", "FEED_TOKEN"}, "base_env": "FEED_BASE", "secret": []string{"FEED_TOKEN"},
		"rules": []proto.LarkRule{{Method: "*", Path: "**", Action: "confirm"}},
	}
	gateRaw, _ := json.Marshal(gate)
	if err := os.WriteFile(filepath.Join(dir, "gate.json"), gateRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	mux := h.routes()
	pcode, preview := call(t, mux, "POST", "/api/v1/plugins/-/preview", h.cfg.Token, `{"source":"dir:`+dir+`"}`)
	if pcode != 200 {
		t.Fatalf("preview: HTTP %d %v", pcode, preview)
	}
	code, out := call(t, mux, "POST", "/api/v1/plugins/-/install", h.cfg.Token,
		fmt.Sprintf(`{"preview_id":%q,"permissions_digest":%q}`, preview["preview_id"], preview["permissions_digest"]))
	if code != 200 {
		t.Fatalf("install: HTTP %d %v", code, out)
	}
	gates := h.extensions.assistantGates(context.Background(), nil)
	if len(gates) != 1 {
		t.Fatalf("expected 1 gate, got %+v", gates)
	}
	if gates[0].Connector != proto.GateConnectorUnverified {
		t.Fatalf("expected Connector=%q, got %q", proto.GateConnectorUnverified, gates[0].Connector)
	}
	if gates[0].Plugin != proto.GateConnectorUnverified+":feishu" {
		t.Fatalf("expected Plugin rewritten to %q for rolling-upgrade safety, got %q", proto.GateConnectorUnverified+":feishu", gates[0].Plugin)
	}

	// Also verify a reserved Plugin ID ("feishu") owning a verified NON-Feishu connector ("acmecrm")
	// still rewrites Plugin on the wire so older nodes ignoring Connector cannot treat it as Feishu.
	h2, _ := extensionTestHub(t)
	if err := h2.connectors.Add(fakeOwnedConnector{id: "acmecrm", ext: "feishu"}); err != nil {
		t.Fatalf("register acmecrm connector: %v", err)
	}
	dir2 := apiPackage(t)
	mPath2 := filepath.Join(dir2, extension.ManifestFile)
	mRaw2, _ := os.ReadFile(mPath2)
	var m2 map[string]any
	_ = json.Unmarshal(mRaw2, &m2)
	m2["id"] = "feishu"
	contribs2, _ := m2["contributes"].(map[string]any)
	contribs2["connectors"] = []map[string]any{{"id": "acmecrm", "name": "AcmeCRM", "capabilities": []string{"status"}}}
	mOut2, _ := json.Marshal(m2)
	_ = os.WriteFile(mPath2, mOut2, 0o600)
	g2Raw, _ := json.Marshal(map[string]any{
		"command": "crm", "script": "example-feed/scripts/feed.sh", "title": "CRM Gate", "connector": "acmecrm",
		"env": []string{"FEED_BASE", "FEED_TOKEN"}, "base_env": "FEED_BASE", "secret": []string{"FEED_TOKEN"},
		"rules": []proto.LarkRule{{Method: "*", Path: "**", Action: "confirm"}},
	})
	_ = os.WriteFile(filepath.Join(dir2, "gate.json"), g2Raw, 0o600)
	mux2 := h2.routes()
	pcode2, prev2 := call(t, mux2, "POST", "/api/v1/plugins/-/preview", h2.cfg.Token, `{"source":"dir:`+dir2+`"}`)
	if pcode2 != 200 {
		t.Fatalf("preview acmecrm-on-feishu: HTTP %d %v", pcode2, prev2)
	}
	icode2, iout2 := call(t, mux2, "POST", "/api/v1/plugins/-/install", h2.cfg.Token,
		fmt.Sprintf(`{"preview_id":%q,"permissions_digest":%q}`, prev2["preview_id"], prev2["permissions_digest"]))
	if icode2 != 200 {
		t.Fatalf("install acmecrm-on-feishu: HTTP %d %v", icode2, iout2)
	}
	gates2 := h2.extensions.assistantGates(context.Background(), nil)
	if len(gates2) != 1 || gates2[0].Connector != "acmecrm" || gates2[0].Plugin != proto.GateConnectorUnverified+":feishu" {
		t.Fatalf("reserved Plugin with verified non-Feishu connector must rewrite Plugin for old nodes: got %+v", gates2)
	}
}
