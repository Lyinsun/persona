package extwire

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/nwverse/persona/server/internal/buswire"
	"github.com/nwverse/persona/server/internal/wireids"
)

type WebBundleReviewJobID string
type WebBundleReviewRunID string
type WebBundleReceiptID string
type WebBundleGrantID string
type WebBundleReviewModelID string

type WebBundleAvailability string

const (
	WebBundleUnreviewed   WebBundleAvailability = "unreviewed"
	WebBundlePendingOwner WebBundleAvailability = "reviewed_pending_owner"
	WebBundleEnabled      WebBundleAvailability = "enabled"
)

type WebBundleVerdict string

const (
	WebBundlePass       WebBundleVerdict = "PASS"
	WebBundleHighRisk   WebBundleVerdict = "HIGH_RISK"
	WebBundleIncomplete WebBundleVerdict = "INCOMPLETE"
)

type WebBundleReviewFailure string

const (
	ReviewUnavailable WebBundleReviewFailure = "review_unavailable"
	ReviewTimeout     WebBundleReviewFailure = "review_timeout"
	ReviewMissing     WebBundleReviewFailure = "review_missing_files"
	ReviewTruncated   WebBundleReviewFailure = "review_truncated"
	ReviewIsolation   WebBundleReviewFailure = "review_isolation"
)

const (
	WebBundleReviewTimeout       = 3 * time.Minute
	webBundleReviewSessionPrefix = "77656272-6576-" // webrev, in the Agent's UUID format
	DeviceWebBundleReview        = "assistant.web_bundle_review"
)

func WebBundleReviewSessionID(id [10]byte) wireids.SessionID {
	id[0] = id[0]&0x0f | 0x40
	id[2] = id[2]&0x3f | 0x80
	return wireids.SessionID(fmt.Sprintf("%s%x-%x-%x", webBundleReviewSessionPrefix, id[:2], id[2:4], id[4:]))
}

// IsWebBundleReviewSession identifies a one-shot review session, whose identity
// is reserved even after the node and manager restart.
func IsWebBundleReviewSession(id string) bool {
	return len(id) == 36 && strings.EqualFold(id[:len(webBundleReviewSessionPrefix)], webBundleReviewSessionPrefix)
}

type WebBundleReviewBinding struct {
	Identity     PageSnapshotIdentity  `json:"identity"`
	ActivationID WebBundleActivationID `json:"activation_id"`
	Digest       PageDigest            `json:"digest"`
	JobID        WebBundleReviewJobID  `json:"job_id"`
	MachineID    wireids.MachineID     `json:"machine_id"` // empty for a review executed entirely by Identity.Manager
	SessionID    wireids.SessionID     `json:"session_id"`
	RunID        WebBundleReviewRunID  `json:"run_id"`
}

type WebBundleReviewJob struct {
	Binding   WebBundleReviewBinding `json:"binding"`
	ExpiresAt time.Time              `json:"expires_at"`
}

type WebBundleReviewRun struct {
	Job      WebBundleReviewJob `json:"job"`
	Snapshot PageSnapshot       `json:"snapshot"`
}

type WebBundleNodeReview struct {
	Run      WebBundleReviewRun `json:"run"`
	Launcher string             `json:"launcher"`
	Model    string             `json:"model,omitempty"`
	Effort   string             `json:"effort,omitempty"`
	Lang     string             `json:"lang"`
}

type WebBundleReviewResult struct {
	Verdict  WebBundleVerdict       `json:"verdict"`
	Summary  string                 `json:"summary"`
	Findings []string               `json:"findings"`
	Failure  WebBundleReviewFailure `json:"failure,omitempty"`
}

func IncompleteWebBundleReview(reason WebBundleReviewFailure) WebBundleReviewResult {
	return WebBundleReviewResult{Verdict: WebBundleIncomplete, Findings: []string{}, Failure: reason}
}

// Valid requires a complete structured report or a known failure. Free text
// from the Agent remains untrusted even when the verdict comes from its result.
func (r WebBundleReviewResult) Valid() bool {
	if r.Verdict != WebBundlePass && r.Verdict != WebBundleHighRisk && r.Verdict != WebBundleIncomplete {
		return false
	}
	if r.Failure != "" {
		return r.Verdict == WebBundleIncomplete && (r.Failure == ReviewUnavailable || r.Failure == ReviewTimeout ||
			r.Failure == ReviewMissing || r.Failure == ReviewTruncated || r.Failure == ReviewIsolation)
	}
	if strings.TrimSpace(r.Summary) == "" || len(r.Summary) > 8192 || r.Findings == nil || len(r.Findings) > 64 {
		return false
	}
	for _, f := range r.Findings {
		if len(f) > 2048 {
			return false
		}
	}
	return true
}

func PlainWebBundleText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return -1
		}
		return r
	}, s)
}

type WebBundleReviewCompletion struct {
	Binding WebBundleReviewBinding `json:"binding"`
	Result  WebBundleReviewResult  `json:"result"`
}

type WebBundleReceipt struct {
	ID WebBundleReceiptID `json:"id"`
	WebBundleReviewBinding
	WebBundleReviewResult
	CreatedAt time.Time `json:"created_at"`
}

type WebBundleIntent struct {
	PageRevision PageRevision `json:"page_revision"`
	Digest       PageDigest   `json:"digest"`
}

type WebBundleReviewerSelection struct {
	Provider string `json:"provider"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
}

type WebBundleReviewModel struct {
	ID            WebBundleReviewModelID `json:"id"`
	Name          string                 `json:"name,omitempty"`
	Efforts       []string               `json:"efforts,omitempty"`
	DefaultEffort string                 `json:"default_effort,omitempty"`
	NoEffort      bool                   `json:"no_effort,omitempty"`
	Default       bool                   `json:"default,omitempty"`
}

type WebBundleReviewOption struct {
	WebBundleReviewerSelection
	Label     string                 `json:"label"`
	Default   bool                   `json:"default,omitempty"`
	Agent     string                 `json:"agent,omitempty"`
	Direct    bool                   `json:"direct,omitempty"`
	MachineID wireids.MachineID      `json:"machine_id,omitempty"`
	Models    []WebBundleReviewModel `json:"models,omitempty"`
}

// WebBundleReviewRequest preserves the page binding accepted from existing
// clients. When omitted, the Hub binds the review to the current activation.
type WebBundleReviewRequest struct {
	WebBundleIntent
	Reviewer *WebBundleReviewerSelection `json:"reviewer,omitempty"`
}

type WebBundleGrant struct {
	ID WebBundleGrantID `json:"id"`
	WebBundleIntent
	ReceiptID   WebBundleReceiptID `json:"receipt_id,omitempty"`
	OwnerDevice wireids.DeviceID   `json:"owner_device"`
	GrantedAt   time.Time          `json:"granted_at"`
}

type WebBundleStatus struct {
	Identity PageSnapshotIdentity `json:"identity"`
	WebBundleIntent
	ActivationID          WebBundleActivationID   `json:"activation_id"`
	Entry                 string                  `json:"entry"`
	ExtensionName         string                  `json:"extension_name,omitempty"`
	PageTitle             string                  `json:"page_title,omitempty"`
	Tier                  WebBundleTier           `json:"tier"`
	State                 WebBundleAvailability   `json:"state"`
	Publisher             string                  `json:"publisher"`
	Provenance            WebBundleProvenance     `json:"provenance"`
	Files                 []PageSnapshotFile      `json:"files"`
	UpgradeDiff           []PageFileChange        `json:"upgrade_diff"`
	UpgradeActions        PageActionDiff          `json:"upgrade_actions,omitzero"`
	StaticScanSummary     StaticScanSummary       `json:"static_scan_summary"`
	ActionContract        PageActionContract      `json:"action_contract"`
	BackendArtifactDigest PageDigest              `json:"backend_artifact_digest,omitempty"`
	Receipt               *WebBundleReceipt       `json:"receipt,omitempty"`
	Grant                 *WebBundleGrant         `json:"grant,omitempty"`
	ReviewJobID           WebBundleReviewJobID    `json:"review_job_id,omitempty"`
	ReviewExpiresAt       time.Time               `json:"review_expires_at,omitzero"`
	ReviewOptions         []WebBundleReviewOption `json:"review_options,omitempty"`
	RiskReport            string                  `json:"risk_report"`
}

type WebBundleOperation string

const (
	WebBundleQuery     WebBundleOperation = "query"
	WebBundleReview    WebBundleOperation = "review"
	WebBundleAuthorize WebBundleOperation = "authorize"
	WebBundleRevoke    WebBundleOperation = "revoke"
	WebBundleServe     WebBundleOperation = "serve"
	WebBundleInvoke    WebBundleOperation = "invoke"
)

const webBundlePath = "/api/v1/extensions/{id}/-/web-bundles/{page}"

func WebBundleRoute(pattern string) WebBundleOperation {
	switch pattern {
	case "GET " + webBundlePath:
		return WebBundleQuery
	case "POST " + webBundlePath + "/review":
		return WebBundleReview
	case "POST " + webBundlePath + "/authorize":
		return WebBundleAuthorize
	case "POST " + webBundlePath + "/revoke":
		return WebBundleRevoke
	case "GET " + webBundleRuntimePath + "/payload":
		return WebBundleServe
	case "POST " + webBundleRuntimePath + "/actions/{action}":
		return WebBundleInvoke
	default:
		return ""
	}
}

const HeaderWebBundleOwnerProof = "X-Persona-Web-Bundle-Owner-Proof"

const (
	CodeWebBundleOwner           = "web_bundle_owner_required"
	CodeWebBundleNotFound        = "web_bundle_not_found"
	CodeWebBundleStale           = "web_bundle_stale"
	CodeWebBundleNeedsPass       = "web_bundle_needs_pass"
	CodeWebBundleInvalidReviewer = "web_bundle_invalid_reviewer"
)

type WebBundleOwnerCommand struct {
	Proof        string                      `json:"proof"`
	MachineID    wireids.MachineID           `json:"machine_id,omitempty"`
	RunOnManager bool                        `json:"run_on_manager,omitempty"`
	Reviewer     *WebBundleReviewerSelection `json:"reviewer,omitempty"`
	Current      *PageSnapshot               `json:"current,omitempty"`
}

type WebBundleOwnerReply struct {
	Status       WebBundleStatus     `json:"status"`
	Run          *WebBundleReviewRun `json:"run,omitempty"`
	RevokedGrant WebBundleGrantID    `json:"revoked_grant,omitempty"`
	Use          *WebBundleUse       `json:"use,omitempty"`
}

// WebBundleUse binds active instances and pending confirmations to one grant.
// An authorization after revocation gives the page a different grant ID.
type WebBundleUse struct {
	Identity       PageSnapshotIdentity `json:"identity"`
	SourceRevision string               `json:"source_revision,omitempty"`
	WebBundleInstance
}

func (s WebBundleStatus) Instance() WebBundleInstance {
	return WebBundleInstance{WebBundleIntent: s.WebBundleIntent, ActivationID: s.ActivationID,
		GrantID: s.Grant.ID, BackendArtifactDigest: s.BackendArtifactDigest}
}

var (
	WebBundlePruneMethod  = buswire.Method[WebBundleInstallation, buswire.None]{Name: "extensions.web_bundle_prune"}
	WebBundleOwnerMethod  = buswire.Method[WebBundleOwnerCommand, WebBundleOwnerReply]{Name: "extensions.web_bundle_owner"}
	WebBundleFinishMethod = buswire.Method[WebBundleReviewCompletion, buswire.None]{Name: "extensions.web_bundle_review_finished"}
	WebBundleUseMethod    = buswire.Method[WebBundleUse, buswire.None]{Name: "extensions.web_bundle_check_use"}
)
