package extwire

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"strings"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/wireids"
)

// WebBundleReviewEvidenceLimit bounds the complete encoded review request.
// The runner also treats a model context rejection as an incomplete review.
const WebBundleReviewEvidenceLimit = 256 << 10

type PageDigest string
type PageRevision string
type WebBundlePageID string
type WebBundleInstallID string
type WebBundleActivationID string
type WebBundleTier string
type WebBundleProvenance string

const (
	WebBundleOfficialSigned   WebBundleProvenance = "official_signed"
	WebBundleThirdPartySigned WebBundleProvenance = "third_party_signed"
	WebBundleUnsigned         WebBundleProvenance = "unsigned"
)

func (source WebBundleProvenance) Valid() bool {
	return source == WebBundleOfficialSigned || source == WebBundleThirdPartySigned || source == WebBundleUnsigned
}

const (
	WebBundleStatic     WebBundleTier = "static"
	WebBundlePrivileged WebBundleTier = "privileged"
)

func (d PageDigest) Valid() bool {
	if len(d) != sha256.Size*2 || string(d) != strings.ToLower(string(d)) {
		return false
	}
	_, err := hex.DecodeString(string(d))
	return err == nil
}

// PageSnapshotRef addresses a slot owned by one owner and one manager. The
// current install is resolved by the Hub, independently of the public page name.
type PageSnapshotRef struct {
	Owner       string              `json:"owner"`
	Manager     string              `json:"manager"`
	ExtensionID wireids.ExtensionID `json:"extension_id"`
	PageID      WebBundlePageID     `json:"page_id"`
}

func (r PageSnapshotRef) Valid() bool {
	for _, id := range []string{r.Owner, r.Manager, string(r.ExtensionID), string(r.PageID)} {
		if id == "" || len(id) > 256 || strings.ContainsAny(id, "/\x00\r\n") {
			return false
		}
	}
	return true
}

type PageSnapshotIdentity struct {
	PageSnapshotRef
	InstallID WebBundleInstallID `json:"install_id"`
}

type PageSnapshotFile struct {
	Path   string     `json:"path"`
	SHA256 PageDigest `json:"sha256"`
	Bytes  int        `json:"bytes"`
}

type StaticScanSummary struct {
	Findings []string `json:"findings"`
}

type PageFileChange struct {
	Path   string     `json:"path"`
	Before PageDigest `json:"before,omitempty"`
	After  PageDigest `json:"after,omitempty"`
}

type PageActionDiff struct {
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
}

// PageSnapshot is the sealed output of the server package verifier. Digest is
// its canonical digest over the identity, tier, entry, manifest, action contract,
// and the privileged backend artifact. PriorDigest records the prior sealed
// package snapshot for the same page when available. The Hub assigns the activation
// and revision. Publisher is populated only by the verified market-signature path.
type PageSnapshot struct {
	Identity              PageSnapshotIdentity `json:"identity"`
	Digest                PageDigest           `json:"digest"`
	ConsentDigest         PageDigest           `json:"consent_digest"`
	Provenance            WebBundleProvenance  `json:"provenance"`
	PriorDigest           PageDigest           `json:"prior_digest,omitempty"`
	SourceRevision        string               `json:"source_revision,omitempty"`
	Tier                  WebBundleTier        `json:"tier"`
	Entry                 string               `json:"entry"`
	Files                 []PageSnapshotFile   `json:"files"`
	Contents              map[string][]byte    `json:"contents"`
	EvidenceTooLarge      bool                 `json:"evidence_too_large,omitempty"`
	ActionContract        PageActionContract   `json:"action_contract"`
	BackendArtifactDigest PageDigest           `json:"backend_artifact_digest,omitempty"`
	Permissions           *wire.Permissions    `json:"permissions,omitempty"`
	StaticScanSummary     StaticScanSummary    `json:"static_scan_summary"`
	UpgradeDiff           []PageFileChange     `json:"upgrade_diff"`
	UpgradeActions        PageActionDiff       `json:"upgrade_actions,omitzero"`
	Publisher             string               `json:"verified_publisher,omitempty"`
}

// ForOwner binds a package verifier's digest to one enrolled owner's page.
// The verifier already sealed the tier, entry, files, actions and backend.
func (s PageSnapshot) ForOwner(ref PageSnapshotRef) (PageSnapshot, bool) {
	source := s.Identity.PageSnapshotRef
	if !s.Digest.Valid() || source.Owner != "" || source.Manager != ref.Manager || source.ExtensionID != ref.ExtensionID || source.PageID != ref.PageID {
		return PageSnapshot{}, false
	}
	s.Identity.PageSnapshotRef = ref
	s.Digest = BoundWebBundleDigest(s.Identity, s.Digest)
	return s, s.Valid()
}

func BoundWebBundleDigest(identity PageSnapshotIdentity, bundle PageDigest) PageDigest {
	data, _ := json.Marshal(struct {
		Identity PageSnapshotIdentity `json:"identity"`
		Bundle   PageDigest           `json:"bundle"`
	}{identity, bundle})
	sum := sha256.Sum256(append([]byte("persona:owner-web-bundle:v1\n"), data...))
	return PageDigest(hex.EncodeToString(sum[:]))
}

func (s PageSnapshot) Valid() bool {
	return s.Provenance.Valid() && s.ConsentDigest.Valid() && s.validManifest()
}

func (s PageSnapshot) validManifest() bool {
	return s.Identity.PageSnapshotRef.Valid() && s.Identity.InstallID != "" && len(s.Identity.InstallID) <= 256 &&
		s.Digest.Valid() && (s.Tier == WebBundleStatic && s.BackendArtifactDigest == "" ||
		s.Tier == WebBundlePrivileged && s.BackendArtifactDigest.Valid()) &&
		s.ActionContract.validFor(s.Tier)
}

// CompleteFiles checks that every manifest entry is available byte-for-byte to
// the reviewer and that the manifest includes the entry point.
func (s PageSnapshot) CompleteFiles() bool {
	if len(s.Files) != len(s.Contents) {
		return false
	}
	entry := false
	seen := make(map[string]bool, len(s.Files))
	for _, f := range s.Files {
		if f.Path == "" || f.Path == "." || f.Path == ".." || path.Clean(f.Path) != f.Path ||
			strings.HasPrefix(f.Path, "../") || path.IsAbs(f.Path) || strings.ContainsAny(f.Path, "\\\x00") || seen[f.Path] {
			return false
		}
		seen[f.Path] = true
		contents, ok := s.Contents[f.Path]
		if !ok || len(contents) != f.Bytes {
			return false
		}
		sum := sha256.Sum256(contents)
		if PageDigest(hex.EncodeToString(sum[:])) != f.SHA256 {
			return false
		}
		entry = entry || f.Path == s.Entry
	}
	return entry
}

type PageSnapshotActivation struct {
	ActivationID WebBundleActivationID `json:"activation_id"`
	PageRevision PageRevision          `json:"page_revision"`
}

type WebBundleSourceVersion struct {
	Digest   PageDigest `json:"digest"`
	Revision string     `json:"revision,omitempty"`
}

// WebBundleInstallation is the verifier's current inventory for one extension.
// It can retire old activations without sending bundle bytes or an owner ID.
type WebBundleInstallation struct {
	ExtensionID wireids.ExtensionID                        `json:"extension_id"`
	InstallID   WebBundleInstallID                         `json:"install_id,omitempty"`
	Pages       map[WebBundlePageID]WebBundleSourceVersion `json:"pages,omitempty"`
}
