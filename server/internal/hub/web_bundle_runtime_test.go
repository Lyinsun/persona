package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/extension/serve"
	"github.com/nwverse/persona/server/internal/extwire"
)

func TestWebBundlePrivilegedBackendProcess(t *testing.T) {
	if os.Getenv("PERSONA_TEST_WEB_BUNDLE_BACKEND") != "1" {
		return
	}
	err := serve.Serve(context.Background(), os.Stdin, os.Stdout, serve.Program{ID: "fixture-privileged", Version: "1.0.0",
		Namespaces: map[string]serve.Handler{
			"ui": func(_ context.Context, method string, raw json.RawMessage) (any, error) {
				var p extension.UIParams
				if err := json.Unmarshal(raw, &p); err != nil {
					return nil, err
				}
				if p.Contribution == "standard" {
					return extension.View{Title: "Standard page", Sections: []extension.Section{{Items: []extension.UIElem{{
						Type: "button", Title: "Open custom page", Action: &extension.UIAction{ID: "open", Push: &extension.Push{UI: "page"}},
					}}}}}, nil
				}
				if method != "action" || p.Contribution != "page" || p.OwnerUIToken != "" {
					return nil, errors.New("unexpected bridge dispatch")
				}
				if p.Values["question"] == "viewer" {
					return extension.ActionResult{Toast: p.Platform, View: &extension.View{State: string(p.ViewerDeviceID)}}, nil
				}
				return extension.ActionResult{Toast: p.Action, View: &extension.View{State: p.Values["question"]}}, nil
			},
		}})
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestWebBundlePrivilegedActionRoutesBindBackendAndRate(t *testing.T) {
	testWebBundlePrivilegedActionRoutes(t, false)
}

func TestWebBundleSingleOwnerPrivilegedActions(t *testing.T) {
	testWebBundlePrivilegedActionRoutes(t, true)
}

func testWebBundlePrivilegedActionRoutes(t *testing.T, personal bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fixture uses a shell launcher")
	}
	h, srv, store := newBusHub(t)
	ctx := t.Context()
	h.cfg.Token = "fixture-master-token"
	if personal {
		h.public.mu.Lock()
		h.public.id = randomToken()
		h.public.mu.Unlock()
	} else if err := h.initHubID(ctx); err != nil {
		t.Fatal(err)
	}
	registerMachine(h, newMachine(h, MachineConfig{ID: "fixture-computer", Name: "Fixture computer"}))
	ownerToken := randomToken()
	device := "dev_" + hashToken(ownerToken)[:12]
	if err := store.CreateDeviceToken(ctx, db.DeviceToken{ID: device, Role: roleFull, Name: "Fixture device", Kind: "ios"}, hashToken(ownerToken)); err != nil {
		t.Fatal(err)
	}
	if !personal {
		owner, err := store.CreateOwnerSubject(ctx, h.hubID(), "Fixture owner", "fixture-admin", "Test enrollment")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnrollOwner(ctx, h.hubID(), device, owner.Subject, "fixture-admin", "Test enrollment", 0); err != nil {
			t.Fatal(err)
		}
	}
	webBundleManager(t, h, srv, assistantwire.AssistantID, func(context.Context, extwire.WebBundleReviewRun) extwire.WebBundleReviewResult {
		return extwire.WebBundleReviewResult{Verdict: extwire.WebBundlePass, Summary: "Reviewed all files.", Findings: []string{}}
	})

	const base = "/api/v1/extensions/fixture-privileged"
	const ownerPath = base + "/-/web-bundles/page"
	const actionPath = base + "/web-bundles/page/actions/"
	const entry = `<button id="solve">Solve</button><script src="local.js"></script><link rel="stylesheet" href="local.css">`
	const script = `document.getElementById("solve").addEventListener("click", () => persona.invokeAction("solve", {}))`
	const style = `button { font-weight: bold }`
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("web/privileged/page/index.html", entry, 0o600)
	write("web/privileged/page/local.js", script, 0o600)
	write("web/privileged/page/local.css", style, 0o600)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launcher := fmt.Sprintf("#!/bin/sh\nPERSONA_TEST_WEB_BUNDLE_BACKEND=1 exec %q -test.run=^TestWebBundlePrivilegedBackendProcess$\n", self)
	write("bin/backend", launcher, 0o700)
	manifest := fmt.Sprintf(`{"manifest_version":1,"id":"fixture-privileged","name":"Fixture extension","version":"1.0.0",
		"engines":{"plugin_protocol":1},"runtime":{"command":{%q:"bin/backend"}},"activation_events":["on_startup"],"clients":["web","ios"],
		"contributes":{"ui":[{"id":"page","title":"Custom page","placement":"extension_page","clients":["web"],"fallback_ui":"standard",
		"web_bundle":{"tier":"privileged","entry":"index.html","allowed_actions":["solve","reset"],"action_metadata":{"reset":{"destructive":true}},"files":[
		{"path":"index.html","sha256":"%x","bytes":%d},{"path":"local.css","sha256":"%x","bytes":%d},{"path":"local.js","sha256":"%x","bytes":%d}]}},
		{"id":"standard","title":"Standard page","placement":"nav_page"}]}}`, runtime.GOOS+"-"+runtime.GOARCH,
		sha256.Sum256([]byte(entry)), len(entry), sha256.Sum256([]byte(style)), len(style), sha256.Sum256([]byte(script)), len(script))
	write(extension.ManifestFile, manifest, 0o600)
	addDev := func() {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"dir": dir})
		r := httptest.NewRequest(http.MethodPost, "/api/v1/extensions/-/dev", bytes.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Authorization", "Bearer "+h.cfg.Token)
		r.Header.Set(ManagerHeader, assistantwire.AssistantID)
		w := httptest.NewRecorder()
		h.routes().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("AddDev: %d %s", w.Code, w.Body)
		}
	}
	addDev()
	clientPlatform := ""
	request := func(method, path string, body any) (int, string) {
		t.Helper()
		var data []byte
		if body != nil {
			data, _ = json.Marshal(body)
		}
		r, err := http.NewRequestWithContext(ctx, method, srv.URL+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+ownerToken)
		r.Header.Set("Accept-Language", "en")
		r.Header.Set(extwire.HeaderDevice, "dev_ffffffffffff")
		r.Header.Set("X-Persona-Client", clientPlatform)
		r.Header.Set(ManagerHeader, assistantwire.AssistantID)
		resp, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(out)
	}
	status := func() extwire.WebBundleStatus {
		t.Helper()
		code, body := request(http.MethodGet, ownerPath, nil)
		var s extwire.WebBundleStatus
		if code != http.StatusOK || json.Unmarshal([]byte(body), &s) != nil {
			t.Fatalf("status: %d %s", code, body)
		}
		return s
	}
	enable := func() extwire.WebBundleStatus {
		t.Helper()
		s := status()
		if s.State != extwire.WebBundlePendingOwner || s.Receipt != nil || s.Grant != nil {
			t.Fatalf("expected a single owner decision: %+v", s)
		}
		if code, body := request(http.MethodPost, ownerPath+"/authorize", s.WebBundleIntent); code != http.StatusOK {
			t.Fatalf("authorize: %d %s", code, body)
		}
		return status()
	}

	const discovery = "/api/v1/extensions/-/ui?platform="
	if code, body := request(http.MethodGet, discovery+"web", nil); code != http.StatusOK ||
		!strings.Contains(body, `"id":"page","title":"Custom page","placement":"extension_page"`) ||
		!strings.Contains(body, `"web_bundle":{"tier":"privileged","entry":"index.html"},"fallback_ui":"standard"`) {
		t.Fatalf("Web discovery of custom page: %d %s", code, body)
	}
	if code, body := request(http.MethodGet, discovery+"web&placement=nav_page", nil); code != http.StatusOK ||
		!strings.Contains(body, `"id":"standard"`) || strings.Contains(body, `"id":"page"`) {
		t.Fatalf("sidebar discovery: %d %s", code, body)
	}
	if code, body := request(http.MethodPost, base+"/-/ui/standard?platform=web", json.RawMessage(`{"context":{"ui_version":3}}`)); code != http.StatusOK ||
		!strings.Contains(body, `"push":{"ui":"page"}`) {
		t.Fatalf("parent view pushing a custom subpage: %d %s", code, body)
	}
	if code, body := request(http.MethodGet, discovery+"ios", nil); code != http.StatusOK ||
		strings.Contains(body, `"web_bundle"`) || !strings.Contains(body, `"id":"page"`) || !strings.Contains(body, `"id":"standard"`) {
		t.Fatalf("iOS discovery of fallback: %d %s", code, body)
	}
	for _, platform := range []string{"ios", "web"} {
		if code, body := request(http.MethodPost, base+"/-/ui/page?platform="+platform, struct{}{}); code != http.StatusOK ||
			!strings.Contains(body, `"title":"Standard page"`) {
			t.Fatalf("declarative %s alias must never dispatch the custom contribution: %d %s", platform, code, body)
		}
	}

	initial := enable()
	if code, body := request(http.MethodGet, base+"/web-bundles/page/payload?digest="+string(initial.Digest), nil); code != http.StatusOK {
		t.Fatalf("privileged payload: %d %s", code, body)
	} else {
		var bundle extwire.WebBundlePayload
		if json.Unmarshal([]byte(body), &bundle) != nil || bundle.HTML != entry || bundle.Resources.Scripts["local.js"] != script ||
			bundle.Resources.Styles["local.css"] != style {
			t.Fatalf("incomplete local resources: %s", body)
		}
	}
	valid := extwire.WebBundleActionRequest{WebBundleInstance: initial.Instance(), UserGesture: true, Payload: map[string]string{"question": "example input"}}
	viewer := valid
	viewer.Payload = map[string]string{"question": "viewer"}
	checkViewer := func(query, platform, id string) {
		t.Helper()
		code, body := request(http.MethodPost, actionPath+"solve"+query, viewer)
		var result extwire.WebBundleActionResponse
		if code != http.StatusOK || json.Unmarshal([]byte(body), &result) != nil || result.Toast != platform || string(result.State) != id {
			t.Fatalf("expected platform %q, viewer %q: %d %s", platform, id, code, body)
		}
	}
	checkViewer("", "web", device)
	clientPlatform = "android/1.0"
	checkViewer("", "android", device)
	checkViewer("?platform=ios", "ios", device)
	clientPlatform = ""
	for _, tc := range []struct {
		name  string
		alter func(*extwire.WebBundleActionRequest)
	}{
		{"activation", func(in *extwire.WebBundleActionRequest) { in.ActivationID = "another-activation" }},
		{"revision", func(in *extwire.WebBundleActionRequest) { in.PageRevision = "another-revision" }},
		{"grant", func(in *extwire.WebBundleActionRequest) { in.GrantID = "another-grant" }},
		{"digest", func(in *extwire.WebBundleActionRequest) { in.Digest = extwire.PageDigest(strings.Repeat("f", 64)) }},
		{"backend", func(in *extwire.WebBundleActionRequest) {
			in.BackendArtifactDigest = extwire.PageDigest(strings.Repeat("f", 64))
		}},
	} {
		bad := valid
		tc.alter(&bad)
		if code, body := request(http.MethodPost, actionPath+"solve", bad); code != http.StatusConflict {
			t.Fatalf("stale %s: %d %s", tc.name, code, body)
		}
	}
	missingGesture := valid
	missingGesture.UserGesture = false
	if code, body := request(http.MethodPost, actionPath+"solve", missingGesture); code != http.StatusForbidden || !strings.Contains(body, "web_bundle_gesture_required") {
		t.Fatalf("missing gesture: %d %s", code, body)
	}
	if code, body := request(http.MethodPost, actionPath+"anything", valid); code != http.StatusForbidden || !strings.Contains(body, "web_bundle_action_forbidden") {
		t.Fatalf("unlisted action: %d %s", code, body)
	}
	if code, body := request(http.MethodPost, actionPath+"reset", valid); code != http.StatusForbidden || !strings.Contains(body, "web_bundle_confirmation_required") {
		t.Fatalf("missing confirmation: %d %s", code, body)
	}
	oversized := valid
	oversized.Payload = map[string]string{"question": strings.Repeat("a", extwire.WebBundleActionBytesMost)}
	if code, body := request(http.MethodPost, actionPath+"solve", oversized); code != http.StatusBadRequest {
		t.Fatalf("oversized action: %d %s", code, body)
	}
	approved := valid
	approved.Confirmed = true
	if code, body := request(http.MethodPost, actionPath+"reset", approved); code != http.StatusOK ||
		!strings.Contains(body, `"toast":"reset"`) || !strings.Contains(body, `"state":"example input"`) {
		t.Fatalf("RPC action dispatch: %d %s", code, body)
	}
	if personal {
		browser := ownerToken
		ownerToken = h.cfg.Token
		checkViewer("", "web", "")
		if code, body := request(http.MethodPost, actionPath+"solve", valid); code != http.StatusOK || !strings.Contains(body, `"toast":"solve"`) {
			t.Fatalf("Hub token using the same personal grant: %d %s", code, body)
		}
		ownerToken = browser
	}
	write(extension.ManifestFile, strings.Replace(manifest, `,"action_metadata":{"reset":{"destructive":true}}`, "", 1), 0o600)
	addDev()
	policyUpdate := status()
	if policyUpdate.State != extwire.WebBundlePendingOwner || policyUpdate.Receipt != nil || policyUpdate.Grant != nil ||
		policyUpdate.Digest == initial.Digest || policyUpdate.ActivationID == initial.ActivationID ||
		policyUpdate.PageRevision == initial.PageRevision || policyUpdate.BackendArtifactDigest != initial.BackendArtifactDigest {
		t.Fatalf("weaker confirmation did not require owner consent: %+v", policyUpdate)
	}
	reviewedPolicy := enable()
	if code, body := request(http.MethodPost, actionPath+"reset", valid); code != http.StatusConflict || !strings.Contains(body, extwire.CodeWebBundleStale) {
		t.Fatalf("an earlier grant survived a confirmation-only upgrade: %d %s", code, body)
	}
	valid.WebBundleInstance = reviewedPolicy.Instance()
	write("bin/backend", launcher+"# changed artifact\n", 0o700)
	if code, body := request(http.MethodPost, actionPath+"solve", valid); code != http.StatusConflict {
		t.Fatalf("changed on-disk backend: %d %s", code, body)
	}
	addDev()
	upgraded := status()
	if upgraded.State != extwire.WebBundleEnabled || upgraded.Grant == nil || upgraded.Grant.ID == reviewedPolicy.Grant.ID ||
		upgraded.Digest == reviewedPolicy.Digest || upgraded.BackendArtifactDigest == reviewedPolicy.BackendArtifactDigest {
		t.Fatalf("a backend-only upgrade did not rotate the grant: %+v", upgraded)
	}
	if code, body := request(http.MethodPost, actionPath+"solve", valid); code != http.StatusConflict {
		t.Fatalf("stale action after fresh authorization: %d %s", code, body)
	}
	valid.WebBundleInstance = upgraded.Instance()
	for range 8 {
		if code, body := request(http.MethodPost, actionPath+"solve", valid); code != http.StatusOK {
			t.Fatalf("action within the page rate: %d %s", code, body)
		}
	}
	if code, body := request(http.MethodPost, actionPath+"solve", valid); code != http.StatusTooManyRequests {
		t.Fatalf("page rate limit: %d %s", code, body)
	}
	if code, body := request(http.MethodPost, ownerPath+"/revoke", upgraded.WebBundleIntent); code != http.StatusOK {
		t.Fatalf("revoke: %d %s", code, body)
	}
	if code, body := request(http.MethodPost, actionPath+"solve", valid); code != http.StatusConflict {
		t.Fatalf("revoked action: %d %s", code, body)
	}
}
