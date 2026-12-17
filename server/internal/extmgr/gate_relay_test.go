package extmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona/server/internal/extension"
	pserve "github.com/nwverse/persona/server/internal/extension/serve"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A relayed call (#12904) reaches the extension's socket with the token put on it as the gate says, the path, query,
// passed headers and body as the node sent them; the caller's own Authorization never; and the answer comes back whole.
func TestRelayToSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "gr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "x.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	type seen struct{ method, path, query, auth, accept, body string }
	got := make(chan seen, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("Accept"), string(b)}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "no=1")
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	auth := &proto.GateAuth{Header: "Authorization", Value: "Bearer ${T}"}
	ans, err := relayToSocket(context.Background(), sock, "quota-x", auth, map[string]string{"T": "tok"}, proto.GateRelayParams{
		Command: "quota-x", Method: "POST", Path: "/accounts", Query: "fresh=1", Body: []byte(`{"a":1}`),
		Header: map[string][]string{"Accept": {"application/json"}, "Authorization": {"Bearer theirs"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := <-got
	if s != (seen{"POST", "/accounts", "fresh=1", "Bearer tok", "application/json", `{"a":1}`}) {
		t.Errorf("the extension saw %+v", s)
	}
	if ans.Status != http.StatusTeapot || string(ans.Body) != `{"ok":true}` || ans.Header["Content-Type"][0] != "application/json" {
		t.Errorf("answer %+v", ans)
	}
	if _, ok := ans.Header["Set-Cookie"]; ok {
		t.Error("a header outside the few passed back came back")
	}

	if _, err := relayToSocket(context.Background(), filepath.Join(dir, "gone.sock"), "quota-x", auth, nil,
		proto.GateRelayParams{Method: "GET", Path: "/accounts"}); err == nil {
		t.Error("no socket: no error")
	}
}

func TestRelayToSocketRejectsInvalidPathsAndPreservesSafeEncoding(t *testing.T) {
	dir, err := os.MkdirTemp("", "gr-path")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "x.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	type seen struct{ path, escaped, query string }
	got := make(chan seen, 32)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.URL.Path, r.URL.EscapedPath(), r.URL.RawQuery}
		w.WriteHeader(http.StatusOK)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	auth := &proto.GateAuth{Header: "Authorization", Value: "Bearer ${T}"}
	badPaths := []string{
		"",
		"relative",
		"//accounts",
		"/accounts//list",
		"/./accounts",
		"/public/../admin",
		"/accounts?injected=1",
		"/accounts#/safe",
		`/accounts\admin`,
		"/accounts\x00",
		"/public/%2e%2e/admin",
		"/accounts%2fadmin",
		"/accounts%3finjected=1",
		"/accounts%23/safe",
		"/accounts%5cadmin",
		"/accounts/100%",
		"/accounts/%zz",
	}
	for _, bp := range badPaths {
		if _, err := relayToSocket(context.Background(), sock, "quota-x", auth, map[string]string{"T": "tok"},
			proto.GateRelayParams{Command: "quota-x", Method: "GET", Path: bp}); err == nil {
			t.Errorf("relayToSocket accepted invalid path %q", bp)
		}
	}
	select {
	case s := <-got:
		t.Fatalf("invalid path reached extension socket: %+v", s)
	default:
	}

	// Valid unescaped and already-percent-encoded paths (e.g. gateContextRead's url.PathEscape IDs)
	// must arrive cleanly without double-encoding or splitting.
	goodPaths := []struct {
		in          string
		query       string
		wantPath    string
		wantEscaped string
	}{
		{"/items/a b", "fresh=1", "/items/a b", "/items/a%20b"},
		{"/conversations/chat%5B1%5D", "", "/conversations/chat[1]", "/conversations/chat%5B1%5D"},
		{"/messages/msg%7B1%7D%7C2", "", "/messages/msg{1}|2", "/messages/msg%7B1%7D%7C2"},
		{"/items/a%20b", "k=v", "/items/a b", "/items/a%20b"},
		{"/items/a%2Bb", "", "/items/a+b", "/items/a%2Bb"},
	}
	for _, tc := range goodPaths {
		ans, err := relayToSocket(context.Background(), sock, "quota-x", auth, map[string]string{"T": "tok"},
			proto.GateRelayParams{Command: "quota-x", Method: "GET", Path: tc.in, Query: tc.query})
		if err != nil || ans.Status != http.StatusOK {
			t.Fatalf("valid path %q failed: status=%d err=%v", tc.in, ans.Status, err)
		}
		s := <-got
		want := seen{path: tc.wantPath, escaped: tc.wantEscaped, query: tc.query}
		if s != want {
			t.Fatalf("path %q: extension saw %+v, want %+v", tc.in, s, want)
		}
	}
}

func TestGateRelayRouteDigestSensitivity(t *testing.T) {
	baseAuth := &proto.GateAuth{Header: "Authorization", Value: "Bearer ${TOKEN}"}
	baseEnv := map[string]string{"TOKEN": "tok-1"}
	d0, ok := gateRelayRouteDigest("ext.lark", "agent", "/tmp/lark1.sock", baseAuth, baseEnv)
	if !ok || d0 == "" {
		t.Fatal("expected non-empty relay route digest")
	}
	if d0Again, ok := gateRelayRouteDigest("ext.lark", "agent", "/tmp/lark1.sock", baseAuth, baseEnv); !ok || d0Again != d0 {
		t.Fatal("digest must be deterministic")
	}
	// Missing auth variable, missing auth spec, or non-absolute socket must refuse digest generation.
	if _, ok := gateRelayRouteDigest("ext.lark", "agent", "/tmp/lark1.sock", baseAuth, map[string]string{}); ok {
		t.Fatal("missing referenced credential variable must refuse digest generation")
	}
	if _, ok := gateRelayRouteDigest("ext.lark", "agent", "relative.sock", baseAuth, baseEnv); ok {
		t.Fatal("non-absolute socket must refuse digest generation")
	}
	if _, ok := gateRelayRouteDigest("ext.lark", "agent", "/tmp/lark1.sock", nil, baseEnv); ok {
		t.Fatal("nil auth must refuse digest generation")
	}
	cases := []struct {
		name   string
		id     string
		cont   string
		socket string
		auth   *proto.GateAuth
		env    map[string]string
	}{
		{"extension_id", "ext.other", "agent", "/tmp/lark1.sock", baseAuth, baseEnv},
		{"contribution", "ext.lark", "other", "/tmp/lark1.sock", baseAuth, baseEnv},
		{"socket", "ext.lark", "agent", "/tmp/lark2.sock", baseAuth, baseEnv},
		{"auth_header", "ext.lark", "agent", "/tmp/lark1.sock", &proto.GateAuth{Header: "X-Token", Value: "Bearer ${TOKEN}"}, baseEnv},
		{"token_value", "ext.lark", "agent", "/tmp/lark1.sock", baseAuth, map[string]string{"TOKEN": "tok-2"}},
	}
	for _, tc := range cases {
		got, ok := gateRelayRouteDigest(tc.id, tc.cont, tc.socket, tc.auth, tc.env)
		if !ok || got == d0 {
			t.Fatalf("gateRelayRouteDigest must change when %s changes (ok=%v got=%q)", tc.name, ok, got)
		}
	}
	// Side-effecting GET/HEAD routes (with or without path prefix, raw or percent-encoded) must be classified as writes.
	gf := &extension.GateFile{PathPrefix: "/agent/v1"}
	for _, tc := range []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodGet, "/agent/v1/contacts/my-link", true},
		{http.MethodGet, "/agent/v1/contacts/my%2Dlink", true},
		{http.MethodHead, "/agent/v1/maintenance/export", true},
		{http.MethodHead, "/%61gent/v1/maintenance/%65xport", true},
		{http.MethodGet, "/conversations/c1/qr-code", true},
		{http.MethodGet, "/conversations/c1/qr%2dcode", true},
		{http.MethodGet, "/agent/v1/conversations/c1", false},
		{http.MethodGet, "/agent/v1/conversations/chat%5B1%5D", false},
		{http.MethodPost, "/agent/v1/conversations/c1/messages", true},
	} {
		decoded, ok := parseGateRelayPath(tc.path)
		if !ok {
			t.Fatalf("parseGateRelayPath(%q) failed unexpectedly", tc.path)
		}
		if got := isGateRelayWrite(gf, tc.method, decoded); got != tc.want {
			t.Fatalf("isGateRelayWrite(%s %s -> %s) = %v, want %v", tc.method, tc.path, decoded, got, tc.want)
		}
	}
}

func serveGateRelayExtensionForTest() {
	sock := os.Getenv("PERSONA_TEST_GATE_RELAY_SOCK")
	token := os.Getenv("PERSONA_TEST_GATE_RELAY_TOKEN")
	_ = pserve.Serve(context.Background(), os.Stdin, os.Stdout, pserve.Program{
		ID:      "gate-relay-test",
		Version: "1.0.0",
		Namespaces: map[string]pserve.Handler{
			"assistant": func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				if method == "credentials" {
					env := map[string]string{"RELAY_SOCK": sock}
					if token != "" {
						env["RELAY_TOKEN"] = token
					}
					return map[string]any{"env": env}, nil
				}
				return nil, pserve.UnknownMethod(method)
			},
		},
	})
}

type countingUnixListener struct {
	net.Listener
	accepted atomic.Int32
}

func (l *countingUnixListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

func TestManagerRelayGateEnforcesRouteDigestBeforeDialing(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "gr-hub")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "relay.sock")
	rawLn, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ln := &countingUnixListener{Listener: rawLn}
	type seen struct{ method, path, auth string }
	got := make(chan seen, 8)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.Method, r.URL.Path, r.Header.Get("Authorization")}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	pkgDir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pkgDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pkgDir, "skills", "relay-skill", "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	launcher := fmt.Sprintf("#!/bin/sh\nPERSONA_TEST_PLUGIN=gaterelay PERSONA_TEST_GATE_RELAY_SOCK=%q PERSONA_TEST_GATE_RELAY_TOKEN=%q exec %q \"$@\"\n", sock, "tok-live", self)
	if err := os.WriteFile(filepath.Join(pkgDir, "bin", "relay"), []byte(launcher), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "skills", "relay-skill", "SKILL.md"), []byte("---\nname: relay-skill\ndescription: Relayed gate test.\n---\nTest.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "skills", "relay-skill", "scripts", "ol.sh"), []byte("#!/bin/bash\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gateJSON := `{"command":"ol-relay","script":"relay-skill/scripts/ol.sh","title":"RelayTest","env":["RELAY_BASE","RELAY_SOCK","RELAY_TOKEN"],"socket_env":"RELAY_SOCK","base_env":"RELAY_BASE","secret":["RELAY_TOKEN"],"path_prefix":"/agent/v1","auth":{"header":"Authorization","value":"Bearer ${RELAY_TOKEN}"},"rules":[{"method":"GET","path":"**","action":"allow"}]}`
	if err := os.WriteFile(filepath.Join(pkgDir, "gate.json"), []byte(gateJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"manifest_version":1,"id":"gate-relay-test","name":"Gate Relay Test","version":"1.0.0","engines":{"plugin_protocol":1},"runtime":{"command":{%q:"bin/relay"}},"activation_events":["on_startup"],"contributes":{"assistant":[{"id":"agent","skills":["skills/relay-skill"],"gate":"gate.json"}]}}`, runtime.GOOS+"-"+runtime.GOARCH)
	if err := os.WriteFile(filepath.Join(pkgDir, extension.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	h, _ := extensionTestHub(t)
	m := newMachine(h, MachineConfig{ID: "mac-1", Name: "Mac"})
	h.machines = []*Machine{m}
	h.byID = map[string]*Machine{"mac-1": m}

	ctx := context.Background()
	if _, err := h.extensions.reg.AddDevContext(ctx, pkgDir, nil, nil); err != nil {
		t.Fatal(err)
	}
	waitLong(t, "gate-relay-test plugin ready", func() bool {
		hp := h.extensions.get("gate-relay-test")
		return hp != nil && hp.proc != nil && hp.proc.Ready()
	})

	gates := h.extensions.assistantGates(ctx, nil)
	if len(gates) != 1 || gates[0].Command != "ol-relay" || gates[0].RelayRouteDigest == "" {
		t.Fatalf("unexpected published gates: %+v", gates)
	}
	publishedDigest := gates[0].RelayRouteDigest

	callRelay := func(params proto.GateRelayParams) (proto.GateRelayAnswer, error) {
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		res, err := h.RelayGate(ctx, "mac-1", raw)
		if err != nil {
			return proto.GateRelayAnswer{}, err
		}
		return res.(proto.GateRelayAnswer), nil
	}

	// Missing or mismatched route digest on writes (including percent-encoded side-effecting
	// GET/HEAD routes) and mismatched digest on reads must be rejected before dialing the socket.
	rejected := []struct {
		name   string
		params proto.GateRelayParams
	}{
		{"post_missing_digest", proto.GateRelayParams{Command: "ol-relay", Method: http.MethodPost, Path: "/agent/v1/conversations/c1/messages", Body: []byte(`{"text":"hi"}`)}},
		{"write_get_unencoded_missing_digest", proto.GateRelayParams{Command: "ol-relay", Method: http.MethodGet, Path: "/agent/v1/contacts/my-link"}},
		{"write_get_percent_encoded_missing_digest", proto.GateRelayParams{Command: "ol-relay", Method: http.MethodGet, Path: "/agent/v1/contacts/my%2Dlink"}},
		{"write_head_encoded_prefix_and_path_missing_digest", proto.GateRelayParams{Command: "ol-relay", Method: http.MethodHead, Path: "/%61gent/v1/maintenance/%65xport"}},
		{"write_get_unprefixed_encoded_missing_digest", proto.GateRelayParams{Command: "ol-relay", Method: http.MethodGet, Path: "/conversations/c1/qr%2dcode"}},
		{"read_mismatched_digest", proto.GateRelayParams{Command: "ol-relay", Method: http.MethodGet, Path: "/agent/v1/conversations/c1", ExpectedRouteDigest: "wrong-digest"}},
		{"write_encoded_mismatched_digest", proto.GateRelayParams{Command: "ol-relay", Method: http.MethodGet, Path: "/agent/v1/contacts/my%2Dlink", ExpectedRouteDigest: "wrong-digest"}},
	}
	for _, tc := range rejected {
		_, err := callRelay(tc.params)
		var re *rpc.Error
		if !errors.As(err, &re) || re.Code != extension.CodePermissionDenied {
			t.Fatalf("%s: err = %v, want rpc permission_denied", tc.name, err)
		}
		if dials := ln.accepted.Load(); dials != 0 {
			t.Fatalf("%s: hub dialed socket %d times on rejected relay", tc.name, dials)
		}
	}

	// Matching digest allows the percent-encoded side-effecting GET through, delivering the decoded path.
	ans, err := callRelay(proto.GateRelayParams{
		Command:             "ol-relay",
		Method:              http.MethodGet,
		Path:                "/agent/v1/contacts/my%2Dlink",
		ExpectedRouteDigest: publishedDigest,
	})
	if err != nil || ans.Status != http.StatusOK || ans.RouteDigest != publishedDigest {
		t.Fatalf("verified encoded side-effecting GET failed: ans=%+v err=%v", ans, err)
	}
	s := <-got
	if s != (seen{method: http.MethodGet, path: "/agent/v1/contacts/my-link", auth: "Bearer tok-live"}) {
		t.Fatalf("upstream saw %+v", s)
	}

	// Ordinary read without ExpectedRouteDigest still forwards and reports the live RouteDigest.
	readAns, err := callRelay(proto.GateRelayParams{
		Command: "ol-relay",
		Method:  http.MethodGet,
		Path:    "/agent/v1/conversations/c1",
	})
	if err != nil || readAns.Status != http.StatusOK || readAns.RouteDigest != publishedDigest {
		t.Fatalf("ordinary read failed: ans=%+v err=%v", readAns, err)
	}
	s = <-got
	if s != (seen{method: http.MethodGet, path: "/agent/v1/conversations/c1", auth: "Bearer tok-live"}) {
		t.Fatalf("upstream read saw %+v", s)
	}
	if dials := ln.accepted.Load(); dials != 2 {
		t.Fatalf("accepted socket connections = %d, want 2", dials)
	}
}
