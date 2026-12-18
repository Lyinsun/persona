package hub

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/extwire"
)

// TestURLSignExtensionSelfRouteE2E verifies the full 1:1 isolated Hub HTTP lifecycle for extension self-signing:
// default-off enforcement -> explicit security.extension_self_url_sign allowlist -> real pext_ bearer auth ->
// POST /api/v1/auth/url-sign -> browser GET/HEAD without Bearer carrying ?sig=v1.... -> opaque-origin sandbox CSP
// enforcement (no allow-same-origin, blocking localStorage["persona.token"] theft) -> immediate invalidation on
// revocation, config rollback, manager disconnect, Hub restart, or API prefix removal.
func TestURLSignExtensionSelfRouteE2E(t *testing.T) {
	const (
		extID   = "lead-workbench"
		otherID = "other-ext"
		mgrID   = assistantwire.AssistantID
	)

	var (
		mu         sync.Mutex
		gotHeaders http.Header
		gotPath    string
		gotQuery   string
	)
	mgrHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHeaders = r.Header.Clone()
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/lead-workbench/kanban":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			// Intentionally weak/hostile extension headers: Hub must overwrite CSP, drop Report-Only/Set-Cookie/Clear-Site-Data/Refresh, and force private, no-store.
			w.Header().Set("Cache-Control", "public, max-age=3600")
			w.Header().Set("Content-Security-Policy", "default-src * 'unsafe-inline'")
			w.Header().Set("Content-Security-Policy-Report-Only", "default-src *")
			w.Header().Set("Set-Cookie", "evil=1; Path=/")
			w.Header().Set("Clear-Site-Data", `"storage"`)
			w.Header().Set("Refresh", "0; url=https://evil.example.com")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<!doctype html><title>Kanban</title>"))
		case "/api/v1/extensions/lead-workbench/panel":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<!doctype html><title>Panel</title>"))
		default:
			http.NotFound(w, r)
		}
	})

	hb, fx, srv := relayTestHubServing(t, mgrHandler)
	extToken := fx.issue(extID, "Lead Workbench", []string{extwire.ScopeTodosRead, extwire.ScopeAgentsRead, extwire.ScopeNotify})
	otherToken := fx.issue(otherID, "Other Ext", nil)
	extHash := hashToken(extToken)

	reportAPIs := func(apis []extwire.APIPrefix) {
		t.Helper()
		hb.keepExtReport(mgrID, &extwire.Report{APIs: apis})
	}
	reportAPIs([]extwire.APIPrefix{
		{Prefix: "lead-workbench", Extension: extID},
		{Prefix: "other-ext", Extension: otherID},
	})

	signWith := func(bearer string, urls []string, extraHeaders map[string]string) (*http.Response, []byte) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"urls": urls})
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/auth/url-sign", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, raw
	}

	// 0. Default-off: with Security.ExtensionSelfURLSign empty (or wildcard "*"), extension self-signing is strictly refused.
	if resp, raw := signWith(extToken, []string{"/api/v1/lead-workbench/kanban"}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("default-off url-sign: status=%d body=%s, want 403", resp.StatusCode, raw)
	}
	hb.cfg.Security.ExtensionSelfURLSign = []string{"*"}
	if resp, raw := signWith(extToken, []string{"/api/v1/lead-workbench/kanban"}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wildcard url-sign must be refused: status=%d body=%s, want 403", resp.StatusCode, raw)
	}

	// Enable strictly for lead-workbench only; other-ext remains refused even for its own route.
	hb.cfg.Security.ExtensionSelfURLSign = []string{extID}
	if resp, raw := signWith(otherToken, []string{"/api/v1/other-ext/page"}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-allowlisted extension url-sign: status=%d body=%s, want 403", resp.StatusCode, raw)
	}

	// 1. Mint signed URL for own API prefix route and direct extension route.
	resp, raw := signWith(extToken, []string{"/api/v1/lead-workbench/kanban", "/api/v1/extensions/lead-workbench/panel?tab=1"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/url-sign with pext_: status=%d body=%s", resp.StatusCode, raw)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("url-sign Cache-Control = %q, want no-store", cc)
	}
	var out struct {
		URLs      []string  `json:"urls"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode url-sign response: %v", err)
	}
	if len(out.URLs) != 2 {
		t.Fatalf("urls len = %d, want 2", len(out.URLs))
	}
	kanbanSigned := out.URLs[0]
	panelSigned := out.URLs[1]
	if strings.Contains(kanbanSigned, extToken) || strings.Contains(kanbanSigned, "token=") {
		t.Fatalf("signed URL leaked token: %s", kanbanSigned)
	}
	// Verify claims.EH is blinded and never contains the raw SHA-256 hash of pext_.
	sigParts := strings.Split(extractSigParam(t, kanbanSigned), ".")
	if len(sigParts) != 3 {
		t.Fatalf("unexpected sig parts: %q", kanbanSigned)
	}
	decodedClaims, err := base64.RawURLEncoding.DecodeString(sigParts[1])
	if err != nil {
		t.Fatalf("decode claims: %v", err)
	}
	if strings.Contains(string(decodedClaims), extHash) {
		t.Fatalf("signed URL claims must blind pext_ hash, found raw hash in %s", decodedClaims)
	}
	if !strings.HasPrefix(kanbanSigned, "/api/v1/lead-workbench/kanban?sig=v1.") {
		t.Fatalf("unexpected signed kanban URL: %s", kanbanSigned)
	}
	if ttl := time.Until(out.ExpiresAt); ttl <= 0 || ttl > urlSignTTL+2*time.Second {
		t.Fatalf("unexpected expires_at ttl=%v", ttl)
	}

	// 2. Browser GET without Authorization header opens own kanban HTML with opaque-origin sandbox CSP & no-store.
	getResp, err := srv.Client().Get(srv.URL + kanbanSigned)
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET signed kanban: status=%d body=%s", getResp.StatusCode, bodyBytes)
	}
	if !strings.Contains(string(bodyBytes), "<title>Kanban</title>") {
		t.Fatalf("unexpected kanban body: %s", bodyBytes)
	}
	if cc := getResp.Header.Get("Cache-Control"); cc != signedNoStoreHeader {
		t.Fatalf("signed kanban Cache-Control = %q, want %q", cc, signedNoStoreHeader)
	}
	csp := getResp.Header.Get("Content-Security-Policy")
	if csp != signedExtSandboxCSP {
		t.Fatalf("signed kanban CSP = %q, want %q", csp, signedExtSandboxCSP)
	}
	if strings.Contains(csp, "allow-same-origin") {
		t.Fatalf("signed kanban CSP must never include allow-same-origin: %q", csp)
	}
	if ro := getResp.Header.Get("Content-Security-Policy-Report-Only"); ro != "" {
		t.Fatalf("signed kanban must strip CSP-Report-Only, got %q", ro)
	}
	if sc := getResp.Header.Get("Set-Cookie"); sc != "" {
		t.Fatalf("signed kanban must strip Set-Cookie, got %q", sc)
	}
	if csd := getResp.Header.Get("Clear-Site-Data"); csd != "" {
		t.Fatalf("signed kanban must strip Clear-Site-Data, got %q", csd)
	}
	if rf := getResp.Header.Get("Refresh"); rf != "" {
		t.Fatalf("signed kanban must strip Refresh, got %q", rf)
	}
	if nosniff := getResp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	if ref := getResp.Header.Get("Referrer-Policy"); ref != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q, want no-referrer", ref)
	}
	if coop := getResp.Header.Get("Cross-Origin-Opener-Policy"); coop != "same-origin" {
		t.Fatalf("Cross-Origin-Opener-Policy = %q, want same-origin", coop)
	}
	mu.Lock()
	if gotPath != "/api/v1/lead-workbench/kanban" || gotQuery != "" {
		t.Fatalf("relayed request path=%q query=%q, want /api/v1/lead-workbench/kanban with stripped sig", gotPath, gotQuery)
	}
	if gotHeaders.Get(extwire.HeaderRole) != roleExtension || gotHeaders.Get(extwire.HeaderExtension) != extID || gotHeaders.Get(extwire.HeaderScopes) != "" {
		t.Fatalf("relayed headers role=%q ext=%q scopes=%q", gotHeaders.Get(extwire.HeaderRole), gotHeaders.Get(extwire.HeaderExtension), gotHeaders.Get(extwire.HeaderScopes))
	}
	mu.Unlock()

	// 3. HEAD succeeds; direct extension path succeeds with sandbox CSP; POST/DELETE/tamper/re-sign fail closed with 401.
	for _, tc := range []struct {
		name   string
		method string
		path   string
		hdrs   map[string]string
		want   int
	}{
		{"head_ok", http.MethodHead, kanbanSigned, nil, http.StatusOK},
		{"direct_panel_ok", http.MethodGet, panelSigned, nil, http.StatusOK},
		{"post_rejected", http.MethodPost, kanbanSigned, nil, http.StatusUnauthorized},
		{"delete_rejected", http.MethodDelete, kanbanSigned, nil, http.StatusUnauthorized},
		{"manager_header_rejected", http.MethodGet, kanbanSigned, map[string]string{ManagerHeader: mgrID}, http.StatusUnauthorized},
		{"query_tamper_rejected", http.MethodGet, kanbanSigned + "&x=1", nil, http.StatusUnauthorized},
		{"path_swap_rejected", http.MethodGet, strings.Replace(kanbanSigned, "/kanban", "/board", 1), nil, http.StatusUnauthorized},
		{"resign_rejected", http.MethodPost, "/api/v1/auth/url-sign?sig=" + url.QueryEscape(extractSigParam(t, kanbanSigned)), nil, http.StatusUnauthorized},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, nil)
		for k, v := range tc.hdrs {
			req.Header.Set(k, v)
		}
		r, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.want == http.StatusOK && r.Header.Get("Content-Security-Policy") != signedExtSandboxCSP {
			t.Errorf("%s: missing enforced sandbox CSP, got %q", tc.name, r.Header.Get("Content-Security-Policy"))
		}
		r.Body.Close()
		if r.StatusCode != tc.want {
			t.Errorf("%s: status=%d, want %d", tc.name, r.StatusCode, tc.want)
		}
	}

	// 4. Browser GET from public (non-loopback) TLS source still works without X-Persona-Manager-Proof and enforces sandbox CSP.
	pubReq := httptest.NewRequest(http.MethodGet, kanbanSigned, nil)
	pubReq.RemoteAddr = "198.51.100.10:50001"
	pubReq.TLS = &tls.ConnectionState{}
	pubRec := httptest.NewRecorder()
	srv.Config.Handler.ServeHTTP(pubRec, pubReq)
	if pubRec.Code != http.StatusOK || pubRec.Header().Get("Content-Security-Policy") != signedExtSandboxCSP {
		t.Fatalf("public browser GET signed kanban: status=%d csp=%q", pubRec.Code, pubRec.Header().Get("Content-Security-Policy"))
	}

	// 5. Removing lead-workbench from Security.ExtensionSelfURLSign immediately invalidates existing signed URLs (rollback).
	hb.cfg.Security.ExtensionSelfURLSign = nil
	rRollback, err := srv.Client().Get(srv.URL + kanbanSigned)
	if err != nil {
		t.Fatal(err)
	}
	rRollback.Body.Close()
	if rRollback.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after config rollback: status=%d, want 401", rRollback.StatusCode)
	}
	hb.cfg.Security.ExtensionSelfURLSign = []string{extID}

	// 6. Removing the extension's API prefix from the live report immediately rejects previously signed URLs.
	reportAPIs([]extwire.APIPrefix{{Prefix: "other-ext", Extension: otherID}})
	rRemoved, err := srv.Client().Get(srv.URL + kanbanSigned)
	if err != nil {
		t.Fatal(err)
	}
	rRemoved.Body.Close()
	if rRemoved.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after prefix removed: status=%d, want 401", rRemoved.StatusCode)
	}
	reportAPIs([]extwire.APIPrefix{
		{Prefix: "lead-workbench", Extension: extID},
		{Prefix: "other-ext", Extension: otherID},
	})

	// 7. Revoking the pext_ token immediately invalidates cached and uncached signed URLs (even within cache TTL).
	hb.dropRevokedToken(mgrID, extHash)
	rRevoked, err := srv.Client().Get(srv.URL + kanbanSigned)
	if err != nil {
		t.Fatal(err)
	}
	rRevoked.Body.Close()
	if rRevoked.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after dropRevokedToken: status=%d, want 401", rRevoked.StatusCode)
	}

	// 8. Simulate Hub restart (empty in-memory blind/dropped tables): previously minted sig fails immediately with 401.
	hb.ext.calls.mu.Lock()
	hb.ext.calls.dropped = nil
	hb.ext.calls.left = nil
	hb.ext.calls.mu.Unlock()
	hb.clearSignedDeviceCache()
	rRestart, err := srv.Client().Get(srv.URL + kanbanSigned)
	if err != nil {
		t.Fatal(err)
	}
	rRestart.Body.Close()
	if rRestart.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after Hub restart: status=%d, want 401", rRestart.StatusCode)
	}
}

// TestURLSignExtensionAdversarialBoundary verifies least-privilege target confinement, public-ingress proof
// enforcement, fail-closed legacy report handling, and forged-claim rejection for roleExtension.
func TestURLSignExtensionAdversarialBoundary(t *testing.T) {
	const (
		extID   = "lead-workbench"
		otherID = "other-ext"
		mgrID   = assistantwire.AssistantID
	)

	hb, fx, srv := relayTestHubServing(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	hb.cfg.Security.ExtensionSelfURLSign = []string{extID, otherID}
	extToken := fx.issue(extID, "Lead Workbench", []string{extwire.ScopeTodosRead, extwire.ScopeAgentsRead, extwire.ScopeKBRead, extwire.ScopeInboxRead, extwire.ScopeNotify})
	otherToken := fx.issue(otherID, "Other Ext", nil)
	extHash := hashToken(extToken)

	hb.keepExtReport(mgrID, &extwire.Report{
		APIs: []extwire.APIPrefix{
			{Prefix: "lead-workbench", Extension: extID},
			{Prefix: "lead-workbench", Extension: otherID}, // shadowed duplicate must not grant otherID ownership
			{Prefix: "other-ext", Extension: otherID},
			{Prefix: "legacy-prefix", Extension: ""}, // older manager omitting Extension -> fail closed
			{Prefix: "lark", Extension: extID},       // hub-owned migratable prefix -> must still be refused
		},
	})

	routes := srv.Config.Handler
	callSign := func(tok string, urls []string, remoteAddr string, withTLS bool) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"urls": urls})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/url-sign", bytes.NewReader(body))
		req.RemoteAddr = remoteAddr
		if withTLS {
			req.TLS = &tls.ConnectionState{}
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		return rec
	}

	// Forbidden targets (must strictly return 403).
	forbiddenTargets := []struct {
		name string
		tok  string
		url  string
	}{
		{"other_ext_prefix", extToken, "/api/v1/other-ext/kanban"},
		{"shadowed_duplicate_prefix", otherToken, "/api/v1/lead-workbench/kanban"},
		{"prefix_collision_suffix", extToken, "/api/v1/lead-workbench-evil/kanban"},
		{"legacy_unowned_prefix", extToken, "/api/v1/legacy-prefix/view"},
		{"hub_owned_migratable_lark", extToken, "/api/v1/lark/raw/documents/read"},
		{"other_ext_direct", extToken, "/api/v1/extensions/other-ext/page"},
		{"own_dash_config", extToken, "/api/v1/extensions/lead-workbench/-/config"},
		{"own_dash_secrets", extToken, "/api/v1/extensions/lead-workbench/-/secrets/lead_hub_token"},
		{"own_dash_encoded", extToken, "/api/v1/extensions/lead-workbench/%2d/config"},
		{"own_dash_ui", extToken, "/api/v1/extensions/lead-workbench/-/ui/workbench"},
		{"own_web_bundle", extToken, "/api/v1/extensions/lead-workbench/web-bundles/p/payload"},
		{"own_transcription", extToken, "/api/v1/extensions/lead-workbench/transcription/x"},
		{"own_meeting_audio", extToken, "/api/v1/extensions/lead-workbench/meeting-audio/x"},
		{"extensions_list", extToken, "/api/v1/extensions"},
		{"extensions_dash_ui", extToken, "/api/v1/extensions/-/ui"},
		{"core_sessions", extToken, "/api/v1/sessions"},
		{"core_machines", extToken, "/api/v1/machines"},
		{"core_todos_even_with_scope", extToken, "/api/v1/todos"},
		{"core_decisions", extToken, "/api/v1/decisions"},
		{"core_inbox", extToken, "/api/v1/inbox"},
		{"core_kb", extToken, "/api/v1/kb/chats"},
		{"core_assistant", extToken, "/api/v1/assistant"},
		{"core_ws", extToken, "/api/v1/ws"},
		{"foreign_manager_query", extToken, "/api/v1/lead-workbench/kanban?manager=other-mgr"},
		{"multi_manager_query", extToken, "/api/v1/lead-workbench/kanban?manager=" + mgrID + "&manager=other-mgr"},
	}
	for _, tc := range forbiddenTargets {
		rec := callSign(tc.tok, []string{tc.url}, "127.0.0.1:41200", false)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s (%s): got %d %s, want 403", tc.name, tc.url, rec.Code, rec.Body.String())
		}
	}

	// Malformed / traversal / auth / admin / open-redirect targets (must strictly return 400).
	badTargets := []string{
		"/api/v1/admin/devices",
		"/api/v1/auth/tokens",
		"/api/v1/lead-workbench/../sessions",
		"/api/v1/lead-workbench/%2e%2e/sessions",
		"/api/v1/lead-workbench/%2E%2E/admin/devices",
		"/api/v1/lead-workbench/%2f..%2fsessions",
		"/api/v1/lead-workbench//kanban",
		"/api/v1/lead-workbench/kanban%00",
		"/api/v1/lead-workbench/kanban%0d%0a",
		"https://evil.example.com/api/v1/lead-workbench/kanban",
		"//evil.example.com/api/v1/lead-workbench/kanban",
		"javascript:alert(1)",
		"/api/v1/lead-workbench/kanban?token=pext_leak",
		"/api/v1/lead-workbench/kanban?sig=v1.a.b",
		"/api/v1/lead-workbench/kanban#frag",
	}
	for _, rawTarget := range badTargets {
		rec := callSign(extToken, []string{rawTarget}, "127.0.0.1:41200", false)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("bad target %q: got %d %s, want 400", rawTarget, rec.Code, rec.Body.String())
		}
	}

	// Public TLS ingress without X-Persona-Manager-Proof must still reject pext_ calling POST /api/v1/auth/url-sign.
	pubSign := callSign(extToken, []string{"/api/v1/lead-workbench/kanban"}, "198.51.100.10:41200", true)
	if pubSign.Code != http.StatusForbidden || !strings.Contains(pubSign.Body.String(), "extension_token_local_only") {
		t.Fatalf("public pext_ url-sign without manager proof: got %d %s, want 403 extension_token_local_only", pubSign.Code, pubSign.Body.String())
	}

	// Expired signature and forged claims (overlong TTL, injected scopes, missing IatNS, raw unblinded hash) must be rejected.
	p := principal{
		ID:        "extension:" + extID,
		Role:      roleExtension,
		Extension: extID,
		Manager:   mgrID,
		extHash:   extHash,
		extAt:     time.Now().UTC().Add(-10 * time.Minute),
	}
	expiredURL, _, err := hb.signURLForPrincipal(p, "/api/v1/lead-workbench/kanban", time.Now().UTC().Add(-10*time.Minute))
	if err != nil {
		t.Fatalf("sign expired URL: %v", err)
	}
	expReq := httptest.NewRequest(http.MethodGet, expiredURL, nil)
	expReq.RemoteAddr = "127.0.0.1:41201"
	if _, ok, err := hb.verifySignedURL(expReq); err != nil || ok {
		t.Fatalf("expired extension signed URL must fail: ok=%v err=%v", ok, err)
	}

	now := time.Now().UTC()
	validBlind := hb.registerBlindedExtHash(mgrID, extID, extHash, now.Add(urlSignTTL))
	mintForged := func(claims signedURLClaims) string {
		rawClaims, _ := json.Marshal(claims)
		payloadB64 := base64.RawURLEncoding.EncodeToString(rawClaims)
		macB64 := base64.RawURLEncoding.EncodeToString(hb.computeURLSigMAC(payloadB64, "/api/v1/lead-workbench/kanban"))
		return "/api/v1/lead-workbench/kanban?sig=v1." + payloadB64 + "." + macB64
	}
	for name, claims := range map[string]signedURLClaims{
		"overlong_ttl": {
			Exp: now.Add(urlSignTTL + time.Minute).Unix(), ID: "extension:" + extID, R: roleExtension,
			Ext: extID, Mgr: mgrID, EH: validBlind, IatNS: now.UnixNano(),
		},
		"injected_scopes": {
			Exp: now.Add(time.Minute).Unix(), ID: "extension:" + extID, R: roleExtension,
			S: []string{extwire.ScopeTodosRead}, Ext: extID, Mgr: mgrID, EH: validBlind, IatNS: now.UnixNano(),
		},
		"missing_iat": {
			Exp: now.Add(time.Minute).Unix(), ID: "extension:" + extID, R: roleExtension,
			Ext: extID, Mgr: mgrID, EH: validBlind,
		},
		"raw_unblinded_hash": {
			Exp: now.Add(time.Minute).Unix(), ID: "extension:" + extID, R: roleExtension,
			Ext: extID, Mgr: mgrID, EH: extHash, IatNS: now.UnixNano(),
		},
	} {
		req := httptest.NewRequest(http.MethodGet, mintForged(claims), nil)
		req.RemoteAddr = "127.0.0.1:41201"
		if _, ok, err := hb.verifySignedURL(req); err != nil || ok {
			t.Errorf("forged %s: expected reject, got ok=%v err=%v", name, ok, err)
		}
	}
}

func extractSigParam(t *testing.T, signedURL string) string {
	t.Helper()
	u, err := url.Parse(signedURL)
	if err != nil {
		t.Fatal(err)
	}
	sig := u.Query().Get("sig")
	if sig == "" {
		t.Fatalf("missing sig in %q", signedURL)
	}
	return sig
}
