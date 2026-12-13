package extwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/nwverse/persona/sdk/go/wire"
)

func TestWebBundleModelVerdictSchema(t *testing.T) {
	for _, verdict := range []WebBundleVerdict{WebBundlePass, WebBundleHighRisk, WebBundleIncomplete} {
		raw := fmt.Appendf(nil, `{"verdict":%q,"summary":"Reviewed.","findings":[]}`, verdict)
		if got := DecodeWebBundleReviewResult(raw); got.Verdict != verdict || got.Failure != "" || !got.Valid() {
			t.Fatalf("%s: %+v", verdict, got)
		}
	}
	for _, raw := range []string{
		`{"verdict":"pass","summary":"Reviewed.","findings":[]}`,
		`{"Verdict":"PASS","summary":"Reviewed.","findings":[]}`,
		`{"verdict":"PASS","summary":"Reviewed.","findings":[],"unknown":0}`,
		`{"verdict":"PASS","summary":"Reviewed.","findings":[],"failure":""}`,
		`{"verdict":"HIGH_RISK","verdict":"PASS","summary":"Reviewed.","findings":[]}`,
		`{"verdict":"PASS","summary":"Reviewed.","findings":null}`,
		`{"verdict":"PASS","summary":"Reviewed.","findings":[null]}`,
		`{"verdict":"PASS","summary":"Reviewed.","findings":[]} {}`,
		`{"verdict":"PASS","findings":[]}`,
		`{"verdict":"PASS","summary":"Reviewed."}`,
	} {
		if got := DecodeWebBundleReviewResult([]byte(raw)); got.Verdict != WebBundleIncomplete || got.Failure != ReviewTruncated {
			t.Errorf("accepted %s as %+v", raw, got)
		}
	}
}

func TestWebBundleEvidenceSeparatesHostContextAndBundleFiles(t *testing.T) {
	s := PageSnapshot{
		Identity: PageSnapshotIdentity{PageSnapshotRef: PageSnapshotRef{
			Owner: "fixture-owner", Manager: "assistant", ExtensionID: "example", PageID: "page",
		}, InstallID: "fixture-install"},
		Digest: "bundle-digest", PriorDigest: "previous-bundle-digest", SourceRevision: "revision", Tier: WebBundlePrivileged, Entry: "index.html",
		BackendArtifactDigest: "backend-digest",
		ActionContract:        NewPageActionContract([]string{"preview"}),
		UpgradeDiff:           []PageFileChange{{Path: "index.html", Before: "previous-digest"}},
		UpgradeActions:        PageActionDiff{Added: []string{"preview"}},
		Permissions:           &wire.Permissions{Hub: []string{"example.read"}},
		StaticScanSummary:     StaticScanSummary{Findings: []string{"network (index.html)"}},
		Publisher:             "fixture-publisher",
		Contents:              map[string][]byte{"index.html": []byte("<p>Example</p>"), "tile.webp": {0xff, 0x00}},
	}
	for _, path := range []string{"index.html", "tile.webp"} {
		source := s.Contents[path]
		s.Files = append(s.Files, PageSnapshotFile{Path: path, Bytes: len(source), SHA256: PageDigest(fmt.Sprintf("%x", sha256.Sum256(source)))})
	}
	want, err := json.Marshal(map[string]any{
		"trusted_host_context": map[string]any{
			"identity": s.Identity, "digest": s.Digest, "source_revision": s.SourceRevision,
			"tier": s.Tier, "entry": s.Entry, "action_contract": s.ActionContract,
			"backend_artifact_digest": s.BackendArtifactDigest, "is_initial_install": false,
			"upgrade_diff": s.UpgradeDiff, "upgrade_actions": s.UpgradeActions, "permissions": s.Permissions,
			"static_scan_summary": s.StaticScanSummary, "verified_publisher": s.Publisher,
		},
		"untrusted_bundle_files": map[string]any{
			"files": s.Files,
			"contents": map[string]map[string]string{
				"index.html": {"encoding": "utf-8", "data": "<p>Example</p>"},
				"tile.webp":  {"encoding": "base64", "data": "/wA="},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, failure := WebBundleReviewData(s)
	var gotPayload, wantPayload map[string]any
	if failure != "" || json.Unmarshal(raw, &gotPayload) != nil || json.Unmarshal(want, &wantPayload) != nil ||
		!reflect.DeepEqual(gotPayload, wantPayload) {
		t.Fatalf("review evidence: got %s (%s), want %s", raw, failure, want)
	}
}

func TestWebBundleEvidenceInitialInstall(t *testing.T) {
	source := []byte("example")
	digest := PageDigest(fmt.Sprintf("%x", sha256.Sum256(source)))
	for _, tc := range []struct {
		name    string
		prior   PageDigest
		diff    []PageFileChange
		initial bool
	}{
		{name: "no change records", initial: true},
		{name: "initial files", diff: []PageFileChange{{Path: "index.html", After: digest}}, initial: true},
		{name: "recorded prior snapshot", prior: "previous-bundle-digest"},
		{name: "legacy modified file", diff: []PageFileChange{{Path: "index.html", Before: "previous-file-digest", After: digest}}},
		{name: "legacy removed file", diff: []PageFileChange{{Path: "old.html", Before: "previous-file-digest"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := PageSnapshot{
				Tier: WebBundleStatic, Entry: "index.html", ActionContract: NewPageActionContract(nil),
				Files:    []PageSnapshotFile{{Path: "index.html", SHA256: digest, Bytes: len(source)}},
				Contents: map[string][]byte{"index.html": source}, PriorDigest: tc.prior, UpgradeDiff: tc.diff,
			}
			raw, failure := WebBundleReviewData(s)
			var envelope struct {
				HostContext map[string]json.RawMessage `json:"trusted_host_context"`
			}
			if failure != "" || json.Unmarshal(raw, &envelope) != nil {
				t.Fatalf("review evidence: %s (%s)", raw, failure)
			}
			if got := string(envelope.HostContext["is_initial_install"]); got != fmt.Sprint(tc.initial) {
				t.Errorf("is_initial_install = %s, want %t", got, tc.initial)
			}
			if _, ok := envelope.HostContext["backend_artifact_digest"]; ok {
				t.Error("static review evidence included a backend artifact digest")
			}
		})
	}
}

func TestWebBundleEvidenceLimitCountsEncodedBytes(t *testing.T) {
	// Each '<' takes six JSON bytes after escaping.
	source := bytes.Repeat([]byte{'<'}, WebBundleReviewEvidenceLimit/6)
	s := PageSnapshot{Entry: "index.html", Contents: map[string][]byte{"index.html": source},
		Files: []PageSnapshotFile{{Path: "index.html", Bytes: len(source), SHA256: PageDigest(fmt.Sprintf("%x", sha256.Sum256(source)))}}}
	if raw, failure := WebBundleReviewData(s); failure != ReviewTruncated || raw != nil {
		t.Fatalf("large input: %d bytes, failure %s", len(raw), failure)
	}
	source[0] = '>'
	if raw, failure := WebBundleReviewData(s); failure != ReviewMissing || raw != nil {
		t.Fatalf("modified file: %d bytes, failure %s", len(raw), failure)
	}
	s.EvidenceTooLarge = true
	if raw, failure := WebBundleReviewData(s); failure != ReviewTruncated || raw != nil {
		t.Fatalf("oversized snapshot: %d bytes, failure %s", len(raw), failure)
	}
}

func TestWebBundleActionContractWireCompatibility(t *testing.T) {
	for _, input := range []string{`[]`, `["preview"]`, `{"allowed_actions":["preview"]}`, `{"allowed_actions":null}`, `null`} {
		t.Run(input, func(t *testing.T) {
			var contract PageActionContract
			if err := json.Unmarshal([]byte(input), &contract); err != nil {
				t.Fatal(err)
			}
			if !contract.validFor(WebBundleStatic) || contract.validFor(WebBundlePrivileged) != (input != `null`) {
				t.Fatal("unexpected action contract validity")
			}
			encoded, err := json.Marshal(contract)
			if err != nil || string(encoded) != input {
				t.Fatalf("encoded action contract = %s, %v; want %s", encoded, err, input)
			}
		})
	}
	var missing PageSnapshot
	if err := json.Unmarshal([]byte(`{}`), &missing); err != nil || missing.ActionContract.validFor(WebBundleStatic) {
		t.Fatalf("missing action contract accepted: %v", err)
	}
}

func TestWebBundleOwnerBindingRequiresVerifiedSourceAndConsent(t *testing.T) {
	ref := PageSnapshotRef{Manager: "assistant", ExtensionID: "sample", PageID: "page"}
	digest := PageDigest(fmt.Sprintf("%x", sha256.Sum256(nil)))
	snapshot := PageSnapshot{Identity: PageSnapshotIdentity{PageSnapshotRef: ref, InstallID: "installed"},
		Digest: digest, ConsentDigest: digest, Tier: WebBundleStatic, ActionContract: NewPageActionContract(nil), Publisher: "official_signed"}
	ref.Owner = "owner"
	for _, source := range []WebBundleProvenance{"", "key_removed", "official", "future"} {
		snapshot.Provenance = source
		if _, ok := snapshot.ForOwner(ref); ok {
			t.Fatalf("accepted unverified provenance %q", source)
		}
	}
	for _, source := range []WebBundleProvenance{WebBundleUnsigned, WebBundleThirdPartySigned, WebBundleOfficialSigned} {
		snapshot.Provenance = source
		bound, ok := snapshot.ForOwner(ref)
		if !ok || bound.Provenance != source || bound.ConsentDigest != digest || bound.Digest == digest {
			t.Fatalf("wrong owner binding for %q: %+v", source, bound)
		}
	}
	snapshot.ConsentDigest = ""
	if _, ok := snapshot.ForOwner(ref); ok {
		t.Fatal("accepted missing consent digest")
	}
}

func TestWebBundleReviewOptionWireCompatibility(t *testing.T) {
	const old = `{"provider":"launcher.codex","model":"gpt-5.4","effort":"high","label":"Codex","default":true}`
	var option WebBundleReviewOption
	if err := json.Unmarshal([]byte(old), &option); err != nil {
		t.Fatal(err)
	}
	if encoded, err := json.Marshal(option); err != nil || string(encoded) != old {
		t.Fatalf("legacy option encoded as %s, %v", encoded, err)
	}
	option.Agent, option.MachineID = "codex", "fixture-computer"
	option.Models = []WebBundleReviewModel{
		{ID: "gpt-5.4", Name: "GPT 5.4", Efforts: []string{"low", "high"}, DefaultEffort: "low", Default: true},
		{ID: "fixture-small", NoEffort: true},
	}
	want := old[:len(old)-1] + `,"agent":"codex","machine_id":"fixture-computer","models":[` +
		`{"id":"gpt-5.4","name":"GPT 5.4","efforts":["low","high"],"default_effort":"low","default":true},` +
		`{"id":"fixture-small","no_effort":true}]}`
	if encoded, err := json.Marshal(option); err != nil || string(encoded) != want {
		t.Fatalf("catalog option encoded as %s, %v; want %s", encoded, err, want)
	}
}

func TestWebBundleStatusReviewExpiryWireCompatibility(t *testing.T) {
	expiry := time.Date(2026, 12, 4, 12, 3, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		job    WebBundleReviewJobID
		expiry time.Time
		wire   string
	}{
		{name: "inactive"},
		{name: "active", job: "fixture-job", expiry: expiry, wire: `"2026-12-04T12:03:00Z"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := WebBundleStatus{ReviewJobID: tc.job, ReviewExpiresAt: tc.expiry, ActionContract: NewPageActionContract(nil)}
			encoded, err := json.Marshal(status)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			if got := string(fields["review_expires_at"]); got != tc.wire {
				t.Fatalf("review_expires_at = %s, want %s", got, tc.wire)
			}
			if got := string(fields["action_contract"]); got != `[]` {
				t.Fatalf("action_contract = %s, want []", got)
			}
		})
	}
}

func TestWebBundleRuntimeWireCompatibility(t *testing.T) {
	for _, tc := range []struct {
		value any
		wire  string
	}{
		{WebBundleActionResponse{}, `{}`},
		{WebBundleActionResponse{Toast: "Done", State: "extension state"}, `{"toast":"Done","state":"extension state"}`},
		{WebBundleRevokedEvent{Type: EventWebBundleGrantRevoked, Manager: "example", GrantID: "grant-id"},
			`{"type":"extensions.web_bundle_grant_revoked","manager":"example","grant_id":"grant-id"}`},
	} {
		encoded, err := json.Marshal(tc.value)
		if err != nil || string(encoded) != tc.wire {
			t.Errorf("encoded %T = %s (%v), want %s", tc.value, encoded, err, tc.wire)
		}
	}
	if !EventWebBundleGrantRevoked.Valid() || WebBundleEventType("").Valid() || WebBundleEventType("unknown").Valid() {
		t.Error("only the declared Web bundle event type should be valid")
	}
}
