package extwire

import (
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"slices"
	"unicode/utf8"

	"github.com/nwverse/persona/sdk/go/wire"
)

func (r WebBundleReviewRun) Valid() bool {
	b, s := r.Job.Binding, r.Snapshot
	return b.Identity == s.Identity && b.Digest == s.Digest && b.ActivationID != "" && b.JobID != "" && b.RunID != "" &&
		IsWebBundleReviewSession(string(b.SessionID)) && s.validManifest()
}

// WebBundleReviewData separates host context from untrusted bundle files in the
// complete review evidence. It preserves all file bytes.
func WebBundleReviewData(s PageSnapshot) ([]byte, WebBundleReviewFailure) {
	if s.EvidenceTooLarge {
		return nil, ReviewTruncated
	}
	if !s.CompleteFiles() {
		return nil, ReviewMissing
	}
	type content struct {
		Encoding string `json:"encoding"`
		Data     string `json:"data"`
	}
	contents := make(map[string]content, len(s.Contents))
	for p, b := range s.Contents {
		if utf8.Valid(b) {
			contents[p] = content{Encoding: "utf-8", Data: string(b)}
		} else {
			contents[p] = content{Encoding: "base64", Data: base64.StdEncoding.EncodeToString(b)}
		}
	}
	// Older snapshots may record a prior page only through a file change's Before digest.
	isInitialInstall := s.PriorDigest == "" && !slices.ContainsFunc(s.UpgradeDiff, func(change PageFileChange) bool { return change.Before != "" })
	type hostContext struct {
		Identity              PageSnapshotIdentity `json:"identity"`
		Digest                PageDigest           `json:"digest"`
		SourceRevision        string               `json:"source_revision,omitempty"`
		Tier                  WebBundleTier        `json:"tier"`
		Entry                 string               `json:"entry"`
		ActionContract        PageActionContract   `json:"action_contract"`
		BackendArtifactDigest PageDigest           `json:"backend_artifact_digest,omitempty"`
		IsInitialInstall      bool                 `json:"is_initial_install"`
		UpgradeDiff           []PageFileChange     `json:"upgrade_diff"`
		UpgradeActions        PageActionDiff       `json:"upgrade_actions,omitzero"`
		Permissions           *wire.Permissions    `json:"permissions,omitempty"`
		StaticScanSummary     StaticScanSummary    `json:"static_scan_summary"`
		Publisher             string               `json:"verified_publisher,omitempty"`
	}
	type bundleFiles struct {
		Files    []PageSnapshotFile `json:"files"`
		Contents map[string]content `json:"contents"`
	}
	data, err := json.Marshal(struct {
		HostContext hostContext `json:"trusted_host_context"`
		BundleFiles bundleFiles `json:"untrusted_bundle_files"`
	}{
		HostContext: hostContext{
			Identity: s.Identity, Digest: s.Digest, SourceRevision: s.SourceRevision, Tier: s.Tier, Entry: s.Entry,
			ActionContract: s.ActionContract, BackendArtifactDigest: s.BackendArtifactDigest, IsInitialInstall: isInitialInstall,
			UpgradeDiff: s.UpgradeDiff, UpgradeActions: s.UpgradeActions, Permissions: s.Permissions,
			StaticScanSummary: s.StaticScanSummary, Publisher: s.Publisher,
		},
		BundleFiles: bundleFiles{Files: s.Files, Contents: contents},
	})
	if err != nil || len(data) > WebBundleReviewEvidenceLimit {
		return nil, ReviewTruncated
	}
	return data, ""
}

const WebBundleReviewSchema = `{"type":"object","properties":{"verdict":{"type":"string","enum":["PASS","HIGH_RISK","INCOMPLETE"]},"summary":{"type":"string"},"findings":{"type":"array","items":{"type":"string"}}},"required":["verdict","summary","findings"],"additionalProperties":false}`

// DecodeWebBundleReviewResult accepts exactly one verdict object from a model.
// The server supplies failure codes. RejectUnknownMembers is the json/v2
// equivalent of DisallowUnknownFields and also matches field names exactly.
func DecodeWebBundleReviewResult(raw []byte) WebBundleReviewResult {
	var report struct {
		Verdict  WebBundleVerdict `json:"verdict"`
		Summary  string           `json:"summary"`
		Findings []*string        `json:"findings"`
	}
	incomplete := IncompleteWebBundleReview(ReviewTruncated)
	if jsonv2.Unmarshal(raw, &report, jsonv2.RejectUnknownMembers(true)) != nil ||
		report.Findings == nil || len(report.Findings) > 64 {
		return incomplete
	}
	result := WebBundleReviewResult{Verdict: report.Verdict, Summary: report.Summary, Findings: make([]string, len(report.Findings))}
	for i, finding := range report.Findings {
		if finding == nil {
			return incomplete
		}
		result.Findings[i] = *finding
	}
	if !result.Valid() {
		return incomplete
	}
	return result
}
