package extmgr

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/extwire"
)

func TestCheckOpenURLLocalOptInPolicy(t *testing.T) {
	manifest := &extension.Manifest{
		ID: "lead-workbench",
		Contributes: map[string]json.RawMessage{
			"api": json.RawMessage(`[{"id":"lead-workbench","prefix":"lead-workbench"},{"id":"lark","prefix":"lark"},{"id":"todos","prefix":"todos"}]`),
		},
	}
	page := extension.UIItem{ID: "workbench", Placement: "nav_page"}

	// 1. Default policy (allowLocal=false): strictly HTTPS-only, rejects local HTTP and relative paths.
	defaultPolicy := openURLPolicy{}
	if err := checkOpenURLWithPolicy("lead-workbench", manifest, page, "", "https://hub.example.ts.net/api/v1/lead-workbench/kanban?sig=v1.abc.def", defaultPolicy); err != nil {
		t.Fatalf("https kanban rejected under default policy: %v", err)
	}
	for _, raw := range []string{
		"http://127.0.0.1:18660/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"https://user:pass@hub.example.com/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"https://hub.example.ts.net\\evil",
		"javascript:alert(1)",
		"data:text/html,<h1>x</h1>",
		"file:///etc/passwd",
	} {
		if err := checkOpenURLWithPolicy("lead-workbench", manifest, page, "", raw, defaultPolicy); err == nil {
			t.Errorf("default policy must reject %q", raw)
		}
	}

	// 2. Opt-in policy (AllowLocalExtensionOpenURL=true): allows only Hub's own HTTP origin / loopback port
	// or relative same-origin path strictly under the calling extension's routes with ?sig=v1.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/sessions", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /api/v1/lark/raw/documents/read", func(http.ResponseWriter, *http.Request) {})
	m := &Manager{
		cfg: &Config{
			Listen:                     ":18660",
			PublicURL:                  "http://lan-hub.example.test:18660/persona",
			AllowLocalExtensionOpenURL: true,
		},
		apiMux: mux,
	}
	optIn := m.openURLPolicy()

	allowed := []string{
		"https://hub.example.ts.net/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/lead-workbench/kanban?sig=v1.abc_1.def-2",
		"http://localhost:18660/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"http://[::1]:18660/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"http://lan-hub.example.test:18660/persona/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/extensions/lead-workbench/panel?sig=v1.abc.def",
		"/api/v1/extensions/lead-workbench/panel?tab=2&sig=v1.abc.def",
	}
	for _, raw := range allowed {
		if err := checkOpenURLWithPolicy("lead-workbench", manifest, page, "", raw, optIn); err != nil {
			t.Errorf("opt-in policy rejected valid %q: %v", raw, err)
		}
	}

	rejected := []string{
		// External or wrong-port HTTP
		"http://evil.example.com/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"http://127.0.0.1:8790/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"http://localhost:80/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"http://lan-hub.example.test:18660/api/v1/lead-workbench/kanban?sig=v1.abc.def", // missing configured /persona prefix
		// Missing or malformed sig, or carrying ?token=
		"http://127.0.0.1:18660/api/v1/lead-workbench/kanban",
		"http://127.0.0.1:18660/api/v1/lead-workbench/kanban?token=pext_secret",
		"http://127.0.0.1:18660/api/v1/lead-workbench/kanban?sig=v1.abc.def&token=pext_secret",
		"http://127.0.0.1:18660/api/v1/lead-workbench/kanban?sig=v2.abc.def",
		"http://127.0.0.1:18660/api/v1/lead-workbench/kanban?sig=v1.abc.def&sig=v1.x.y",
		// Other extension, hub routes, migratable prefixes, reserved core prefixes, admin/auth, reserved subpaths
		"http://127.0.0.1:18660/api/v1/other-ext/kanban?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/lark/raw/documents/read?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/todos?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/sessions?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/admin/devices?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/auth/tokens?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/extensions/other-ext/panel?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/extensions/lead-workbench/-/config?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/extensions/lead-workbench/web-bundles/p/payload?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/extensions/lead-workbench/transcription/x?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/extensions/lead-workbench/meeting-audio/x?sig=v1.abc.def",
		// Traversal / authority confusion / dangerous schemes
		"http://127.0.0.1:18660/api/v1/lead-workbench/../sessions?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/lead-workbench/%2e%2e/sessions?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/lead-workbench/%2f..%2fsessions?sig=v1.abc.def",
		"http://user@127.0.0.1:18660/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"http://127.0.0.1:18660/api/v1/lead-workbench/kanban?sig=v1.abc.def#frag",
		"//127.0.0.1:18660/api/v1/lead-workbench/kanban?sig=v1.abc.def",
		"javascript:alert(1)",
		"data:text/html,<h1>x</h1>",
		"file:///etc/passwd",
		"vbscript:msgbox(1)",
	}
	for _, raw := range rejected {
		if err := checkOpenURLWithPolicy("lead-workbench", manifest, page, "", raw, optIn); err == nil {
			t.Errorf("opt-in policy must reject %q", raw)
		}
	}

	// 3. Stream UI pageResultWithPolicy enforces the exact same default vs opt-in policy.
	session := &pageSession{extension: "lead-workbench", manifest: manifest, item: page}
	rawLocal, _ := json.Marshal(map[string]any{"open_url": "http://127.0.0.1:18660/api/v1/lead-workbench/kanban?sig=v1.abc.def"})
	if _, err := pageResultWithPolicy(session, rawLocal, defaultPolicy); err == nil {
		t.Fatal("stream pageResult must reject local http under default policy")
	}
	if _, err := pageResultWithPolicy(session, rawLocal, optIn); err != nil {
		t.Fatalf("stream pageResult rejected valid local signed kanban under opt-in policy: %v", err)
	}
	rawEvil, _ := json.Marshal(map[string]any{"open_url": "http://evil.example.com/api/v1/lead-workbench/kanban?sig=v1.abc.def"})
	if _, err := pageResultWithPolicy(session, rawEvil, optIn); err == nil {
		t.Fatal("stream pageResult must reject external http even under opt-in policy")
	}
}

func TestLoadConfigAllowLocalExtensionOpenURL(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hub.json"), []byte(`{"listen":":18660","token":"tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mgrFile := filepath.Join(dir, "manager.json")
	if err := os.WriteFile(mgrFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgDefault, err := LoadConfig(dir, mgrFile)
	if err != nil {
		t.Fatalf("LoadConfig default: %v", err)
	}
	if cfgDefault.AllowLocalExtensionOpenURL {
		t.Fatal("AllowLocalExtensionOpenURL must default to false")
	}

	if err := os.WriteFile(mgrFile, []byte(`{"allow_local_extension_open_url":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgOptIn, err := LoadConfig(dir, mgrFile)
	if err != nil {
		t.Fatalf("LoadConfig opt-in: %v", err)
	}
	if !cfgOptIn.AllowLocalExtensionOpenURL {
		t.Fatal("AllowLocalExtensionOpenURL expected true from manager.json")
	}
}

func TestManagerAuthorizeKeepsURLSignRestricted(t *testing.T) {
	// Manager.authorize does not open POST /api/v1/auth/url-sign on its own; Hub's
	// security.extension_self_url_sign allowlist is the single authoritative gate.
	h := &Manager{}
	tok := h.extTokens.issue("lead-workbench", "Lead Workbench", nil)
	hash := hashToken(tok)

	res := h.authorize(extwire.Authorize{
		Hash:    hash,
		Pattern: "POST /api/v1/auth/url-sign",
		Method:  http.MethodPost,
		Path:    "/api/v1/auth/url-sign",
	})
	if res.OK || res.Extension != "lead-workbench" {
		t.Fatalf("authorize POST /api/v1/auth/url-sign = %+v, want OK=false with Extension=lead-workbench", res)
	}
}
