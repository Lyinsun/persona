package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/bus"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/extmgr"
	"github.com/nwverse/persona/server/internal/extwire"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/wireids"
)

var fixtureWebBundleAPIReviewer = extwire.WebBundleReviewerSelection{Provider: "launcher.fixture-api", Model: "fixture-model", Effort: "high"}

func webBundleManager(t *testing.T, h *Hub, srv *httptest.Server, id string, review func(context.Context, extwire.WebBundleReviewRun) extwire.WebBundleReviewResult) (*extmgr.Manager, *rawBus) {
	t.Helper()
	token := busToken(t, h, id, id)
	var manager atomic.Pointer[extmgr.Manager]
	peer := dialRawBusWith(t, srv, token, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if m := manager.Load(); m != nil {
			if out, handled, err := m.Request(ctx, method, params); handled {
				return out, err
			}
		}
		return nil, errors.New("unexpected manager call")
	})
	settings := &computerAppsSettings{values: map[string]json.RawMessage{}}
	m := extmgr.New(extmgr.Options{Dir: t.TempDir(), Config: &extmgr.Config{}, Store: settings, ManagerID: id, Hub: peer.peer,
		DialRelay: func(ctx context.Context, q string) (*websocket.Conn, error) {
			return bus.DialAt(ctx, srv.URL, token, srv.Client(), devicewire.RelayPath, q)
		},
		WebBundleReviewOptions: func(context.Context) []extwire.WebBundleReviewOption {
			return []extwire.WebBundleReviewOption{
				{WebBundleReviewerSelection: extwire.WebBundleReviewerSelection{Provider: "launcher.codex"},
					Label: "Codex", Default: true, Agent: "codex", MachineID: "fixture-computer"},
				{WebBundleReviewerSelection: extwire.WebBundleReviewerSelection{Provider: fixtureWebBundleAPIReviewer.Provider, Model: "fixture-default", Effort: "low"},
					Label: "Fixture API", Agent: "claude", Direct: true, Models: []extwire.WebBundleReviewModel{
						{ID: "fixture-default", Efforts: []string{"low"}, DefaultEffort: "low", Default: true},
						{ID: extwire.WebBundleReviewModelID(fixtureWebBundleAPIReviewer.Model), Name: "Fixture model", Efforts: []string{fixtureWebBundleAPIReviewer.Effort}},
					}},
			}
		},
		WebBundleReviewer: func(_ context.Context, wanted *extwire.WebBundleReviewerSelection) (wireids.MachineID, func(context.Context, extwire.WebBundleReviewRun) extwire.WebBundleReviewResult, error) {
			switch {
			case wanted == nil:
				return "fixture-computer", review, nil
			case *wanted == fixtureWebBundleAPIReviewer:
				return "", review, nil
			default:
				return "", nil, &rpc.Error{Code: extwire.CodeWebBundleInvalidReviewer}
			}
		},
	})
	manager.Store(m)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("manager did not stop")
		}
	})
	select {
	case <-m.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("manager did not start")
	}
	if err := peer.call("manager.hello", map[string]string{"id": id}, nil); err != nil {
		t.Fatal(err)
	}
	return m, peer
}

func findWebBundleRevocation(app *client, grant extwire.WebBundleGrantID) bool {
	for {
		select {
		case msg := <-app.out:
			var e extwire.WebBundleRevokedEvent
			if json.Unmarshal(msg, &e) == nil && e.Type == extwire.EventWebBundleGrantRevoked &&
				e.Manager == assistantwire.AssistantID && e.GrantID == grant {
				return true
			}
		default:
			return false
		}
	}
}

func TestWebBundleOwnerAPIRequiresAuthenticDeviceNotReview(t *testing.T) {
	h, srv, store := newBusHub(t)
	ctx := context.Background()
	h.cfg.Token = "fixture-master-token"
	if err := h.initHubID(ctx); err != nil {
		t.Fatal(err)
	}
	registerMachine(h, newMachine(h, MachineConfig{ID: "fixture-computer", Name: "Fixture computer"}))
	owner, err := store.CreateOwnerSubject(ctx, h.hubID(), "Fixture owner", "fixture-admin", "Test enrollment")
	if err != nil {
		t.Fatal(err)
	}
	mkDevice := func(enroll bool) string {
		t.Helper()
		token, id := randomToken(), randomToken()
		if err := store.CreateDeviceToken(ctx, db.DeviceToken{ID: id, Role: roleFull, Name: "Fixture device", Kind: "ios"}, hashToken(token)); err != nil {
			t.Fatal(err)
		}
		if enroll {
			if _, err := store.EnrollOwner(ctx, h.hubID(), id, owner.Subject, "fixture-admin", "Test enrollment", 0); err != nil {
				t.Fatal(err)
			}
		}
		return token
	}
	ownerToken, fullToken := mkDevice(true), mkDevice(false)
	type pendingReview struct {
		run      extwire.WebBundleReviewRun
		complete chan struct{}
	}
	started := make(chan pendingReview, 1)
	manager, a := webBundleManager(t, h, srv, assistantwire.AssistantID, func(ctx context.Context, r extwire.WebBundleReviewRun) extwire.WebBundleReviewResult {
		complete := make(chan struct{})
		started <- pendingReview{r, complete}
		select {
		case <-ctx.Done():
			return extwire.IncompleteWebBundleReview(extwire.ReviewUnavailable)
		case <-complete:
			return extwire.WebBundleReviewResult{Verdict: extwire.WebBundlePass, Summary: "Reviewed all files.", Findings: []string{}}
		}
	})
	waitForReview := func() pendingReview {
		t.Helper()
		select {
		case p := <-started:
			return p
		case <-time.After(5 * time.Second):
			t.Fatal("review did not start")
			return pendingReview{}
		}
	}
	const otherManager = "m-1489bb"
	_, b := webBundleManager(t, h, srv, otherManager, nil)
	// AddDev grants development permissions while the package verifier seals
	// the custom page and leaves it gated.
	dir := t.TempDir()
	const content = "<main>Example page</main><script>void 0</script>"
	const raster = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jPioAAAAASUVORK5CYII="
	img, err := base64.StdEncoding.DecodeString(raster)
	if err != nil {
		t.Fatal(err)
	}
	pageDir := filepath.Join(dir, "web", "static", "page")
	if err := os.MkdirAll(pageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	devRequest := func(method, path string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Authorization", "Bearer "+h.cfg.Token)
		r.Header.Set(ManagerHeader, assistantwire.AssistantID)
		reply := httptest.NewRecorder()
		h.routes().ServeHTTP(reply, r)
		return reply
	}
	addDev := func(html string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(pageDir, "index.html"), []byte(html), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pageDir, "tile.png"), img, 0o600); err != nil {
			t.Fatal(err)
		}
		manifest := fmt.Sprintf(`{"manifest_version":1,"id":"fixture-extension","name":"Fixture extension","version":"1.0.0","publisher":"Claimed publisher",
		"contributes":{"prompts":[{"id":"daily","kind":"quick","title":"Daily note","text":"Write a daily note."}],
		"ui":[{"id":"page","title":"Example page","placement":"nav_page","web_bundle":{"tier":"static","entry":"index.html",
		"files":[{"path":"index.html","sha256":"%x","bytes":%d},{"path":"tile.png","sha256":"%x","bytes":%d}]}}]}}`,
			sha256.Sum256([]byte(html)), len(html), sha256.Sum256(img), len(img))
		if err := os.WriteFile(extension.ManifestPath(dir), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		devBody, _ := json.Marshal(map[string]string{"dir": dir})
		added := devRequest(http.MethodPost, "/api/v1/extensions/-/dev", devBody)
		if added.Code != http.StatusOK || !strings.Contains(added.Body.String(), `"source":"dev"`) {
			t.Fatalf("AddDev: %d %s", added.Code, added.Body.String())
		}
	}
	addDev(content)
	const root = "/api/v1/extensions/fixture-extension/-/web-bundles/page"
	api := func(method, path, token, manager string, body []byte) (int, string) {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, method, srv.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Accept-Language", "en")
		r.Header.Set(ManagerHeader, manager)
		r.Header.Set(extwire.HeaderWebBundleOwnerProof, "caller-supplied-proof")
		resp, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(data)
	}
	request := func(method, sub, token, manager string, body []byte) (int, string) {
		return api(method, root+sub, token, manager, body)
	}
	for _, platform := range []string{"web", "desktop", "ios"} {
		code, body := api(http.MethodGet, "/api/v1/extensions/-/ui?platform="+platform, ownerToken, assistantwire.AssistantID, nil)
		want := platform != "ios"
		if code != http.StatusOK || want != strings.Contains(body, `"web_bundle":{"tier":"static","entry":"index.html"}`) {
			t.Fatalf("%s discovery of a backend-free extension: %d %s", platform, code, body)
		}
	}
	query := func() extwire.WebBundleStatus {
		t.Helper()
		code, body := request(http.MethodGet, "", ownerToken, assistantwire.AssistantID, nil)
		var status extwire.WebBundleStatus
		if code != http.StatusOK || json.Unmarshal([]byte(body), &status) != nil {
			t.Fatalf("page status: %d %s", code, body)
		}
		return status
	}
	code, body := request(http.MethodGet, "", ownerToken, assistantwire.AssistantID, nil)
	var initial extwire.WebBundleStatus
	if code != http.StatusOK || json.Unmarshal([]byte(body), &initial) != nil || initial.State != extwire.WebBundlePendingOwner ||
		initial.Provenance != extwire.WebBundleUnsigned || initial.Grant != nil || initial.Receipt != nil ||
		initial.ActivationID == "" || initial.Entry != "index.html" || initial.ExtensionName != "Fixture extension" || initial.PageTitle != "Example page" ||
		initial.Publisher != "unsigned" || len(initial.Files) != 2 || len(initial.UpgradeDiff) != 2 ||
		!strings.Contains(body, "script_element") || strings.Contains(body, `"contents"`) {
		t.Fatalf("page status: %d %s", code, body)
	}
	if opts := initial.ReviewOptions; len(opts) != 2 || !opts[0].Default || opts[0].Provider != "launcher.codex" ||
		opts[0].Direct || opts[0].MachineID != "fixture-computer" || opts[0].Agent != "codex" ||
		opts[1].Default || !opts[1].Direct || opts[1].MachineID != "" || opts[1].Agent != "claude" ||
		len(opts[1].Models) != 2 || !opts[1].Models[0].Default || opts[1].Models[0].DefaultEffort != "low" ||
		opts[1].Models[1].ID != extwire.WebBundleReviewModelID(fixtureWebBundleAPIReviewer.Model) || !slices.Contains(opts[1].Models[1].Efforts, fixtureWebBundleAPIReviewer.Effort) {
		t.Fatalf("typed review options: %+v", opts)
	}
	intent, _ := json.Marshal(initial.WebBundleIntent)
	const runtimePath = "/api/v1/extensions/fixture-extension/web-bundles/page"
	payloadPath := runtimePath + "/payload?digest=" + string(initial.Digest)
	if code, body := api(http.MethodGet, payloadPath, ownerToken, assistantwire.AssistantID, nil); code != http.StatusConflict {
		t.Fatalf("unreviewed payload read: %d %s", code, body)
	}
	for _, token := range []string{h.cfg.Token, fullToken} {
		if code, body := request(http.MethodPost, "/authorize", token, assistantwire.AssistantID, intent); code != http.StatusForbidden || !strings.Contains(body, extwire.CodeWebBundleOwner) {
			t.Fatalf("broad full credential: %d %s", code, body)
		}
		if code, body := api(http.MethodGet, payloadPath, token, assistantwire.AssistantID, nil); code != http.StatusForbidden {
			t.Fatalf("non-owner payload read: %d %s", code, body)
		}
	}
	if code, body := request(http.MethodGet, "", ownerToken, otherManager, nil); code != http.StatusNotFound {
		t.Fatalf("cross-manager routing: %d %s", code, body)
	}
	tier0 := httptest.NewRequest(http.MethodGet, "/api/v1/extensions/-/prompts", nil)
	tier0.RemoteAddr = "127.0.0.1:12345"
	tier0.Header.Set("Authorization", "Bearer "+h.cfg.Token)
	tier0.Header.Set(ManagerHeader, assistantwire.AssistantID)
	prompts := httptest.NewRecorder()
	h.routes().ServeHTTP(prompts, tier0)
	if prompts.Code != http.StatusOK || !strings.Contains(prompts.Body.String(), "Daily note") || len(started) != 0 {
		t.Fatalf("Tier 0 declarative contribution while the custom page is gated: %d %s", prompts.Code, prompts.Body.String())
	}
	withSession := []byte(strings.TrimSuffix(string(intent), "}") + `,"reviewer_session_id":"some-chat"}`)
	if code, body := request(http.MethodPost, "/review", ownerToken, assistantwire.AssistantID, withSession); code != http.StatusBadRequest {
		t.Fatalf("caller supplied reviewer session: %d %s", code, body)
	}
	for _, invalid := range []string{
		`{"reviewer":{"provider":"launcher.fixture-api","machine_id":"another-computer"}}`,
		`{"reviewer":{"provider":"launcher.fixture-api","provider":"launcher.codex"}}`,
		`{"reviewer":{"provider":"launcher.fixture-api","model":"fixture-model","effort":"max"}}`,
		`{"page_revision":"invalid","reviewer":{"provider":"launcher.fixture-api"}}`,
		`{"reviewer":{"provider":"launcher.unconfigured"}}`,
	} {
		if code, body := request(http.MethodPost, "/review", ownerToken, assistantwire.AssistantID, []byte(invalid)); code != http.StatusBadRequest {
			t.Fatalf("invalid reviewer %s: %d %s", invalid, code, body)
		}
	}
	managerSelection, _ := json.Marshal(extwire.WebBundleReviewRequest{WebBundleIntent: initial.WebBundleIntent, Reviewer: &fixtureWebBundleAPIReviewer})
	if code, body := request(http.MethodPost, "/review", fullToken, assistantwire.AssistantID, managerSelection); code != http.StatusForbidden {
		t.Fatalf("configured reviewer without owner proof: %d %s", code, body)
	}
	if code, body := request(http.MethodPost, "/review", ownerToken, assistantwire.AssistantID, intent); code != http.StatusAccepted || !strings.Contains(body, `"review_job_id"`) {
		t.Fatalf("start review: %d %s", code, body)
	}
	review := waitForReview()
	binding := review.run.Job.Binding
	if string(review.run.Snapshot.Contents["index.html"]) != content || binding.Digest != initial.Digest {
		t.Fatal("the reviewer did not receive the registered bytes and digest")
	}
	forged := extwire.WebBundleReviewCompletion{Binding: binding, Result: extwire.WebBundleReviewResult{
		Verdict: extwire.WebBundlePass, Summary: "Synthetic forged result", Findings: []string{},
	}}
	if err := b.call(extwire.WebBundleFinishMethod.Name, forged, nil); err == nil {
		t.Fatal("another manager finished the review")
	}
	forged.Binding.MachineID = ""
	if err := a.call(extwire.WebBundleFinishMethod.Name, forged, nil); err == nil {
		t.Fatal("a node job was completed as an in-manager review")
	}
	forged.Binding = binding
	forged.Binding.RunID = "unbound-run"
	if err := a.call(extwire.WebBundleFinishMethod.Name, forged, nil); err == nil {
		t.Fatal("the manager submitted a completion for an unbound run")
	}
	if err := a.call(extwire.WebBundleOwnerMethod.Name, extwire.WebBundleOwnerCommand{Proof: "caller-supplied-proof"}, nil); err == nil {
		t.Fatal("manager manufactured an owner admission")
	}
	if code, body := request(http.MethodPost, "/authorize", ownerToken, assistantwire.AssistantID, intent); code != http.StatusOK || !strings.Contains(body, `"state":"enabled"`) {
		t.Fatalf("owner decision waited for the optional review: %d %s", code, body)
	}
	close(review.complete)
	eventually(t, 5*time.Second, "receipt from the bound review", func() bool {
		code, body := request(http.MethodGet, "", ownerToken, assistantwire.AssistantID, nil)
		return code == http.StatusOK && strings.Contains(body, `"state":"enabled"`) && strings.Contains(body, "Reviewed all files.")
	})
	code, body = request(http.MethodPost, "/authorize", ownerToken, assistantwire.AssistantID, intent)
	var enabled extwire.WebBundleStatus
	if code != http.StatusOK || json.Unmarshal([]byte(body), &enabled) != nil || enabled.State != extwire.WebBundleEnabled || enabled.Grant == nil {
		t.Fatalf("owner authorization: %d %s", code, body)
	}
	if code, body := api(http.MethodGet, runtimePath+"/payload?digest="+strings.Repeat("f", 64), ownerToken, assistantwire.AssistantID, nil); code != http.StatusConflict {
		t.Fatalf("mismatched payload digest: %d %s", code, body)
	}
	for _, name := range []string{"index.html", "tile.png"} {
		if err := os.WriteFile(filepath.Join(pageDir, name), []byte("changed on disk"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	code, body = api(http.MethodGet, payloadPath, ownerToken, assistantwire.AssistantID, nil)
	var payload extwire.WebBundlePayload
	if code != http.StatusOK || json.Unmarshal([]byte(body), &payload) != nil || payload.HTML != content ||
		payload.Digest != enabled.Digest || payload.Revision != enabled.PageRevision || payload.Entry != "index.html" ||
		payload.Assets["tile.png"] != "data:image/png;base64,"+raster || len(payload.Assets) != 1 {
		t.Fatalf("sealed payload: %d %s", code, body)
	}
	action, _ := json.Marshal(extwire.WebBundleActionRequest{WebBundleInstance: enabled.Instance(), UserGesture: true, Confirmed: true})
	if code, body := api(http.MethodPost, runtimePath+"/actions/open", ownerToken, assistantwire.AssistantID, action); code != http.StatusForbidden {
		t.Fatalf("static action: %d %s", code, body)
	}
	app := appClient(h)
	lease, err := manager.OpenWebBundleUse(ctx, extwire.WebBundleUse{Identity: enabled.Identity, WebBundleInstance: enabled.Instance()})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if code, body := request(http.MethodPost, "/revoke", ownerToken, assistantwire.AssistantID, intent); code != http.StatusOK || !strings.Contains(body, `"state":"reviewed_pending_owner"`) {
		t.Fatalf("revocation: %d %s", code, body)
	}
	select {
	case <-lease.Context().Done():
	default:
		t.Fatal("revocation returned with an active instance and confirmation")
	}
	if err := lease.Check(); err == nil {
		t.Fatal("a revoked confirmation passed its dispatch check")
	}
	if code, body := api(http.MethodGet, payloadPath, ownerToken, assistantwire.AssistantID, nil); code != http.StatusConflict {
		t.Fatalf("revoked payload read: %d %s", code, body)
	}
	if !findWebBundleRevocation(app, enabled.Grant.ID) {
		t.Fatal("the Hub did not queue revocation to app sockets")
	}

	intent, _ = json.Marshal(query().WebBundleIntent)
	code, body = request(http.MethodPost, "/authorize", ownerToken, assistantwire.AssistantID, intent)
	if code != http.StatusOK || json.Unmarshal([]byte(body), &enabled) != nil || enabled.Grant == nil {
		t.Fatalf("reauthorize: %d %s", code, body)
	}
	subsequent, err := manager.OpenWebBundleUse(ctx, extwire.WebBundleUse{Identity: enabled.Identity, WebBundleInstance: enabled.Instance()})
	if err != nil {
		t.Fatal(err)
	}
	defer subsequent.Close()

	addDev("<main>Updated page</main>")
	if subsequent.Context().Err() == nil {
		t.Fatal("the previous activation survived package replacement")
	}
	upgraded := query()
	if upgraded.State != extwire.WebBundleEnabled || upgraded.Digest == initial.Digest || upgraded.Grant == nil || upgraded.Grant.ID == enabled.Grant.ID ||
		upgraded.Identity.InstallID != initial.Identity.InstallID || len(upgraded.UpgradeDiff) != 1 ||
		upgraded.UpgradeDiff[0].Before != initial.Files[0].SHA256 || upgraded.UpgradeDiff[0].After != upgraded.Files[0].SHA256 {
		t.Fatalf("package replacement lost consent, grant rotation or upgrade diff: %+v", upgraded)
	}
	if code, body := request(http.MethodPost, "/authorize", ownerToken, assistantwire.AssistantID, intent); code != http.StatusConflict ||
		!strings.Contains(body, extwire.CodeWebBundleStale) {
		t.Fatalf("stale authorization after replacement: %d %s", code, body)
	}
	if code, body := api(http.MethodGet, payloadPath, ownerToken, assistantwire.AssistantID, nil); code != http.StatusConflict {
		t.Fatalf("obsolete payload after replacement: %d %s", code, body)
	}
	if code, body := request(http.MethodPost, "/review", ownerToken, assistantwire.AssistantID, managerSelection); code != http.StatusConflict ||
		!strings.Contains(body, extwire.CodeWebBundleStale) {
		t.Fatalf("stale explicit review started on replacement: %d %s", code, body)
	}
	upgradedSelection, _ := json.Marshal(extwire.WebBundleReviewRequest{WebBundleIntent: upgraded.WebBundleIntent, Reviewer: &fixtureWebBundleAPIReviewer})
	if code, body := request(http.MethodPost, "/review", ownerToken, assistantwire.AssistantID, upgradedSelection); code != http.StatusAccepted {
		t.Fatalf("review replacement: %d %s", code, body)
	}
	late := waitForReview()
	if b := late.run.Job.Binding; b.MachineID != "" || b.ActivationID != upgraded.ActivationID || b.Digest != upgraded.Digest {
		t.Fatalf("manager review binding: %+v", b)
	}
	addDev(content)
	close(late.complete)
	forged.Binding = late.run.Job.Binding
	if err := a.call(extwire.WebBundleFinishMethod.Name, forged, nil); err == nil {
		t.Fatal("a retired job still had a writable receipt")
	}
	restored := query()
	if restored.Digest != initial.Digest || restored.PageRevision == initial.PageRevision || restored.State != extwire.WebBundleEnabled || restored.Grant == nil || restored.Grant.ID == enabled.Grant.ID {
		t.Fatalf("restoring the old bytes did not rotate the grant: %+v", restored)
	}
	removed := devRequest(http.MethodDelete, "/api/v1/extensions/fixture-extension/-/dev", nil)
	if removed.Code != http.StatusOK {
		t.Fatalf("remove development package: %d %s", removed.Code, removed.Body.String())
	}
	addDev(content)
	if reinstall := query(); reinstall.Identity.InstallID == restored.Identity.InstallID || reinstall.State != extwire.WebBundlePendingOwner || reinstall.Grant != nil {
		t.Fatalf("reinstall resurrected the old approval: %+v", reinstall)
	}
}
