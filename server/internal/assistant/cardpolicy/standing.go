package cardpolicy

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/proto"
)

// ScopeMatchState is the three-state result of testing target paths against revoked standing scopes.
type ScopeMatchState struct{ state uint8 }

var (
	ScopeNoMatch = ScopeMatchState{0}
	ScopeMatch   = ScopeMatchState{1}
	ScopeUnknown = ScopeMatchState{2}
)

// RevokedScope records a durable (machine, directory) standing-authorization revocation with a compact
// repository-identity snapshot captured at revocation time. All fields stay unexported.
type RevokedScope struct {
	machine       string
	directory     string
	resolvedCwd   string
	repoRel       string
	commonDirHash string
	isRepo        bool
	hasIdentity   bool
	overflowed    bool
	identityOnly  bool
}

type revokedScopeJSON struct {
	MachineID     string `json:"machine_id"`
	Directory     string `json:"directory"`
	ResolvedCwd   string `json:"resolved_cwd,omitempty"`
	Root          string `json:"root,omitempty"`
	CommonDir     string `json:"common_dir,omitempty"`
	RepoRel       string `json:"repo_rel,omitempty"`
	CommonDirHash string `json:"common_dir_hash,omitempty"`
	IsRepo        bool   `json:"is_repo,omitempty"`
	HasIdentity   bool   `json:"has_identity,omitempty"`
	Overflowed    bool   `json:"overflowed,omitempty"`
	IdentityOnly  bool   `json:"identity_only,omitempty"`
}

func commonDirDigest(commonDir string) string {
	if commonDir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(commonDir))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func repoRelCovers(broaderRel, narrowerRel string) bool {
	if broaderRel == "" {
		return true
	}
	return broaderRel == narrowerRel || strings.HasPrefix(narrowerRel, broaderRel+"/")
}

func (r RevokedScope) MarshalJSON() ([]byte, error) {
	w := revokedScopeJSON{
		MachineID:     r.machine,
		Directory:     r.directory,
		RepoRel:       r.repoRel,
		CommonDirHash: r.commonDirHash,
		IsRepo:        r.isRepo,
		HasIdentity:   r.hasIdentity,
		Overflowed:    r.overflowed,
		IdentityOnly:  r.identityOnly,
	}
	if !r.overflowed {
		w.ResolvedCwd = r.resolvedCwd
	}
	return json.Marshal(w)
}

func (r *RevokedScope) UnmarshalJSON(raw []byte) error {
	var w revokedScopeJSON
	if err := json.Unmarshal(raw, &w); err != nil {
		return err
	}
	hash := w.CommonDirHash
	if hash == "" && w.CommonDir != "" {
		hash = commonDirDigest(w.CommonDir)
	}
	rel := w.RepoRel
	if rel == "" && w.IsRepo && w.Root != "" && w.ResolvedCwd != "" && standingDirContains(w.Root, w.ResolvedCwd) {
		rel = strings.TrimPrefix(w.ResolvedCwd, w.Root)
	}
	*r = RevokedScope{
		machine:       w.MachineID,
		directory:     w.Directory,
		resolvedCwd:   w.ResolvedCwd,
		repoRel:       rel,
		commonDirHash: hash,
		isRepo:        w.IsRepo,
		hasIdentity:   w.HasIdentity,
		overflowed:    w.Overflowed,
		identityOnly:  w.IdentityOnly,
	}
	return nil
}

const (
	// MaxRevokedScopes bounds retained directory revocation entries (including room reserved for active directory grants).
	MaxRevokedScopes = 64
	// MaxRevokedScopesBytes bounds serialized JSON bytes for retained directory revocation entries.
	MaxRevokedScopesBytes = 16384
)

// RevokedScopeSelector names one retained revocation for selective owner-approved reconciliation.
// All fields stay unexported; JSON unmarshaling accepts machine_id, directory, and optional resolved_cwd.
type RevokedScopeSelector struct {
	machine     string
	directory   string
	resolvedCwd string
}

// NewRevokedScopeSelector constructs a selector for selective revocation removal.
func NewRevokedScopeSelector(machine, directory, resolvedCwd string) RevokedScopeSelector {
	return RevokedScopeSelector{machine: machine, directory: directory, resolvedCwd: resolvedCwd}
}

func (s *RevokedScopeSelector) UnmarshalJSON(raw []byte) error {
	var w struct {
		MachineID   string `json:"machine_id"`
		Directory   string `json:"directory"`
		ResolvedCwd string `json:"resolved_cwd,omitempty"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return err
	}
	*s = RevokedScopeSelector{machine: w.MachineID, directory: w.Directory, resolvedCwd: w.ResolvedCwd}
	return nil
}

// RevokedScopeInput carries a removed or active directory grant's coordinates plus any verified identity
// captured while the grant was live (used as fallback if the node is offline during revocation).
type RevokedScopeInput struct {
	machine       string
	directory     string
	savedIdentity *proto.RepositoryIdentity
}

// NewRevokedScopeInput constructs a RevokedScopeInput for standing revocation updates or capacity checks.
func NewRevokedScopeInput(machine, directory string, savedIdentity *proto.RepositoryIdentity) RevokedScopeInput {
	return RevokedScopeInput{machine: machine, directory: directory, savedIdentity: savedIdentity}
}

// RevokedScopePairs extracts (machine, directory) pairs from RevokedScopeInput slices.
func RevokedScopePairs(inputs []RevokedScopeInput) [][2]string {
	out := make([][2]string, 0, len(inputs))
	for _, in := range inputs {
		out = append(out, [2]string{in.machine, in.directory})
	}
	return out
}

// ValidRepoIdentity reports whether id is a well-formed, normalized version-1 repository identity.
func ValidRepoIdentity(id proto.RepositoryIdentity) bool { return validRepoIdentity(id) }

// ValidCapturedIdentity reports whether id is trustworthy to persist as a captured grant or revocation
// snapshot: either a valid Git repository identity or a node-verified non-repository (NonRepoVerified).
// Legacy nodes returning IsRepo=false without NonRepoVerified are never treated as verified non-repos.
func ValidCapturedIdentity(id proto.RepositoryIdentity) bool {
	return validRepoIdentity(id) && (id.IsRepo || id.NonRepoVerified)
}

// SameVerifiedIdentity reports whether a and b represent the same verified physical and repository coordinates.
func SameVerifiedIdentity(a, b proto.RepositoryIdentity) bool {
	if !ValidCapturedIdentity(a) || !ValidCapturedIdentity(b) {
		return false
	}
	if a.IsRepo != b.IsRepo || a.Cwd != b.Cwd {
		return false
	}
	return !a.IsRepo || (a.Root == b.Root && a.CommonDir == b.CommonDir)
}

func validRepoIdentity(id proto.RepositoryIdentity) bool {
	if id.Version != 1 || !path.IsAbs(id.Cwd) || id.Cwd != path.Clean(id.Cwd) {
		return false
	}
	if !id.IsRepo {
		return true
	}
	return path.IsAbs(id.Root) && id.Root == path.Clean(id.Root) &&
		path.IsAbs(id.CommonDir) && id.CommonDir == path.Clean(id.CommonDir) &&
		standingDirContains(id.Root, id.Cwd)
}

func (r RevokedScope) validSnapshot() bool {
	if !r.hasIdentity {
		return false
	}
	if !r.overflowed && (!path.IsAbs(r.resolvedCwd) || r.resolvedCwd != path.Clean(r.resolvedCwd)) {
		return false
	}
	if !r.isRepo {
		return true
	}
	return r.commonDirHash != "" && (r.repoRel == "" || strings.HasPrefix(r.repoRel, "/"))
}

// Label returns a concise human-readable identifier for approval cards and audit descriptions.
func (r RevokedScope) Label() string {
	if r.hasIdentity && !r.overflowed && r.resolvedCwd != "" && r.resolvedCwd != r.directory {
		return fmt.Sprintf("%s:%s (%s)", r.machine, r.directory, r.resolvedCwd)
	}
	return fmt.Sprintf("%s:%s", r.machine, r.directory)
}

// Key returns a deterministic compact scope key invariant across JSON round-trips.
func (r RevokedScope) Key() string {
	resolved := r.resolvedCwd
	if r.overflowed {
		resolved = ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%t\x00%t\x00%t\x00%t",
		r.machine, r.directory, resolved, r.repoRel, r.commonDirHash, r.isRepo, r.hasIdentity, r.overflowed, r.identityOnly)))
	return "rs_" + base64.RawURLEncoding.EncodeToString(sum[:12])
}

// UnverifiedTargetKey returns a deterministic key naming one exact target path whose identity could not be
// verified when the owner saw the card. Owner Start exempts only that exact path while it remains unverified
// (never another path, never a revoked scope, and never a path whose identity later becomes readable).
func UnverifiedTargetKey(machine, dir string) string {
	sum := sha256.Sum256([]byte(machine + "\x00" + dir))
	return "ut_" + base64.RawURLEncoding.EncodeToString(sum[:12])
}

// FilterRevokedScopes returns scopes excluding any entry whose Key appears in confirmedKeys.
func FilterRevokedScopes(scopes []RevokedScope, confirmedKeys []string) []RevokedScope {
	if len(scopes) == 0 || len(confirmedKeys) == 0 {
		return scopes
	}
	confirmed := make(map[string]bool, len(confirmedKeys))
	for _, k := range confirmedKeys {
		confirmed[k] = true
	}
	var out []RevokedScope
	for _, sc := range scopes {
		if !confirmed[sc.Key()] {
			out = append(out, sc)
		}
	}
	return out
}

// MergeScopeKeys returns a deduplicated union of scope keys preserving order.
func MergeScopeKeys(base, extra []string) []string {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, list := range [][]string{base, extra} {
		for _, k := range list {
			if k != "" && !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out
}

// CarryForwardGrantIdentity returns a freshly verified identity from read when available, or otherwise
// carries forward the verified saved identity of a removed grant for the exact same (machine, directory).
func CarryForwardGrantIdentity(machine, directory string, removed []RevokedScopeInput, read func(machine, dir string) (proto.RepositoryIdentity, bool)) *proto.RepositoryIdentity {
	if read != nil {
		if id, ok := read(machine, directory); ok && ValidCapturedIdentity(id) {
			cp := id
			return &cp
		}
	}
	for _, rem := range removed {
		if rem.machine == machine && rem.directory == directory && rem.savedIdentity != nil && ValidCapturedIdentity(*rem.savedIdentity) {
			cp := *rem.savedIdentity
			return &cp
		}
	}
	return nil
}

// NewRevokedScope builds a RevokedScope preserving the exact validated machine and directory names.
// Only verified snapshots (Git repo or NonRepoVerified non-repo) populate physical/repository coordinates.
func NewRevokedScope(machine, directory string, id *proto.RepositoryIdentity) (RevokedScope, bool) {
	if machine == "" || directory == "" || strings.ContainsRune(machine, '\n') || strings.ContainsRune(directory, '\n') {
		return RevokedScope{}, false
	}
	sc := RevokedScope{machine: machine, directory: directory}
	if id != nil && ValidCapturedIdentity(*id) {
		sc.hasIdentity = true
		sc.resolvedCwd = id.Cwd
		sc.isRepo = id.IsRepo
		if id.IsRepo {
			sc.commonDirHash = commonDirDigest(id.CommonDir)
			sc.repoRel = strings.TrimPrefix(id.Cwd, id.Root)
		}
	}
	return sc, true
}

// scopeProvablySubsumes reports whether broader provably covers every coordinate narrower protects,
// including physical descendants AND (when narrower is a Git repository) all external linked worktrees
// sharing narrower's CommonDir. A non-Git parent never subsumes a child Git repository.
func scopeProvablySubsumes(broader, narrower RevokedScope) bool {
	if broader.machine != narrower.machine || !broader.validSnapshot() || !narrower.validSnapshot() || broader.overflowed || narrower.overflowed || (broader.identityOnly && !narrower.identityOnly) {
		return false
	}
	if !standingDirContains(broader.resolvedCwd, narrower.resolvedCwd) {
		return false
	}
	if !narrower.isRepo {
		return true
	}
	return broader.isRepo && broader.commonDirHash == narrower.commonDirHash && repoRelCovers(broader.repoRel, narrower.repoRel)
}

// regrantCoversRevokedScope reports whether an explicitly owner-reapproved verified grant identity covers
// every coordinate protected by sc. Non-Git parents never clear child Git repo revocations, and unresolved
// or byte-overflowed revocations require explicit owner reconciliation rather than automatic clearing.
func regrantCoversRevokedScope(grant proto.RepositoryIdentity, sc RevokedScope) bool {
	if !ValidCapturedIdentity(grant) || !sc.validSnapshot() || sc.overflowed {
		return false
	}
	if !sc.isRepo {
		return standingDirContains(grant.Cwd, sc.resolvedCwd)
	}
	return grant.IsRepo && commonDirDigest(grant.CommonDir) == sc.commonDirHash &&
		repoRelCovers(strings.TrimPrefix(grant.Cwd, grant.Root), sc.repoRel)
}

// AppendRevokedScope appends sc and compacts only entries provably subsumed on every protected coordinate.
// Distinct physical/repository identities under the same alias spelling are always preserved, and live
// denials are never overwritten or evicted.
func AppendRevokedScope(scopes []RevokedScope, sc RevokedScope) []RevokedScope {
	if sc.machine == "" || sc.directory == "" {
		return scopes
	}
	out := make([]RevokedScope, 0, len(scopes)+1)
	for _, existing := range scopes {
		if !sc.hasIdentity && !existing.hasIdentity && existing.machine == sc.machine && existing.directory == sc.directory {
			return slices.Clone(scopes)
		}
		if sc.hasIdentity && existing.hasIdentity && existing.machine == sc.machine {
			if scopeProvablySubsumes(existing, sc) {
				return slices.Clone(scopes)
			}
			if scopeProvablySubsumes(sc, existing) {
				continue
			}
		}
		out = append(out, existing)
	}
	out = append(out, sc)
	return out
}

// ClearRegrantedScope removes revoked scopes provably covered by an explicitly owner-regranted scope.
// Unresolved (!hasIdentity) or overflowed revocations are never cleared by string match alone and
// require explicit owner reconciliation (remove_revoked_scopes / clear_revoked_scopes).
func ClearRegrantedScope(scopes []RevokedScope, machine, directory string, id *proto.RepositoryIdentity) []RevokedScope {
	if len(scopes) == 0 || machine == "" || directory == "" || id == nil || !ValidCapturedIdentity(*id) {
		return scopes
	}
	var out []RevokedScope
	for _, sc := range scopes {
		if sc.machine == machine && regrantCoversRevokedScope(*id, sc) {
			continue
		}
		out = append(out, sc)
	}
	return out
}

// RemoveRevokedScopes selectively removes entries matching selectors (for explicit owner-approved
// reconciliation) and returns the remaining scopes plus the removed entries for card display.
func RemoveRevokedScopes(scopes []RevokedScope, selectors []RevokedScopeSelector) (remaining, removed []RevokedScope) {
	if len(scopes) == 0 || len(selectors) == 0 {
		return slices.Clone(scopes), nil
	}
	matches := func(sc RevokedScope) bool {
		for _, sel := range selectors {
			if sel.machine == "" || sel.directory == "" {
				continue
			}
			if sc.machine != sel.machine || sc.directory != sel.directory {
				continue
			}
			if sel.resolvedCwd != "" && sc.resolvedCwd != sel.resolvedCwd {
				continue
			}
			return true
		}
		return false
	}
	for _, sc := range scopes {
		if matches(sc) {
			removed = append(removed, sc)
			continue
		}
		remaining = append(remaining, sc)
	}
	return remaining, removed
}

// UpdateRevokedScopes computes net scope changes without saved grant snapshots.
func UpdateRevokedScopes(base []RevokedScope, removed, added [][2]string, read func(machine, dir string) (proto.RepositoryIdentity, bool)) []RevokedScope {
	inputs := make([]RevokedScopeInput, 0, len(removed))
	for _, pair := range removed {
		inputs = append(inputs, NewRevokedScopeInput(pair[0], pair[1], nil))
	}
	return UpdateRevokedScopesWithSnapshots(base, inputs, added, read)
}

// UpdateRevokedScopesWithSnapshots computes net scope changes:
//   - Replacing a grant for the same (machine, directory) in one edit is treated as an edit and records the
//     previous identity as revoked only when online verification confirms the alias now points elsewhere.
//   - Removing a grant preserves its saved live identity as a mandatory protection floor (never replaced by a
//     moved online target or legacy negative), records any distinct current verified target, and when no saved
//     identity exists on a legacy node (valid non-repo without NonRepoVerified) scopes the hold to that
//     directory itself rather than the whole machine.
//   - Newly added verified grants clear scopes they provably cover; overflow compaction never evicts entries.
func UpdateRevokedScopesWithSnapshots(base []RevokedScope, removed []RevokedScopeInput, added [][2]string, read func(machine, dir string) (proto.RepositoryIdentity, bool)) []RevokedScope {
	type cacheEntry struct {
		id proto.RepositoryIdentity
		ok bool
	}
	cache := map[[2]string]cacheEntry{}
	readRaw := func(pair [2]string) (proto.RepositoryIdentity, bool) {
		if read == nil {
			return proto.RepositoryIdentity{}, false
		}
		if c, seen := cache[pair]; seen {
			return c.id, c.ok
		}
		id, ok := read(pair[0], pair[1])
		ok = ok && validRepoIdentity(id)
		cache[pair] = cacheEntry{id: id, ok: ok}
		return id, ok
	}
	readVerified := func(pair [2]string) *proto.RepositoryIdentity {
		id, ok := readRaw(pair)
		if !ok || !ValidCapturedIdentity(id) {
			return nil
		}
		return &id
	}
	addedExact := make(map[[2]string]bool, len(added))
	for _, pair := range added {
		addedExact[pair] = true
	}
	scopes := slices.Clone(base)
	for _, rem := range removed {
		pair := [2]string{rem.machine, rem.directory}
		var savedID *proto.RepositoryIdentity
		if rem.savedIdentity != nil && ValidCapturedIdentity(*rem.savedIdentity) {
			cp := *rem.savedIdentity
			savedID = &cp
		}
		rawID, rawOK := readRaw(pair)
		var curID *proto.RepositoryIdentity
		if rawOK && ValidCapturedIdentity(rawID) {
			cp := rawID
			curID = &cp
		}
		if addedExact[pair] {
			if savedID != nil && curID != nil && !SameVerifiedIdentity(*savedID, *curID) {
				if sc, ok := NewRevokedScope(rem.machine, rem.directory, savedID); ok {
					sc.identityOnly = true
					scopes = AppendRevokedScope(scopes, sc)
				}
			}
			continue
		}
		if savedID != nil {
			if sc, ok := NewRevokedScope(rem.machine, rem.directory, savedID); ok {
				scopes = AppendRevokedScope(scopes, sc)
			}
			if curID != nil && !SameVerifiedIdentity(*savedID, *curID) {
				if sc, ok := NewRevokedScope(rem.machine, rem.directory, curID); ok {
					scopes = AppendRevokedScope(scopes, sc)
				}
			}
			continue
		}
		if curID != nil {
			if sc, ok := NewRevokedScope(rem.machine, rem.directory, curID); ok {
				scopes = AppendRevokedScope(scopes, sc)
			}
		} else if rawOK && !rawID.IsRepo {
			// Legacy node returning a resolved non-repo without NonRepoVerified: scope the hold to the
			// directory itself (and its physical descendants) without expanding to the entire machine.
			if sc, ok := NewRevokedScope(rem.machine, rem.directory, nil); ok {
				sc.hasIdentity, sc.resolvedCwd, sc.isRepo = true, rawID.Cwd, false
				scopes = AppendRevokedScope(scopes, sc)
			}
		} else if sc, ok := NewRevokedScope(rem.machine, rem.directory, nil); ok {
			scopes = AppendRevokedScope(scopes, sc)
		}
	}
	for _, pair := range added {
		scopes = ClearRegrantedScope(scopes, pair[0], pair[1], readVerified(pair))
	}
	return boundRevokedScopesBytes(scopes)
}

// boundRevokedScopesBytes enforces MaxRevokedScopesBytes conservatively without ever dropping an entry:
// if expanded symlink targets push serialized JSON above the limit, the longest resolved_cwd strings are
// replaced by overflowed=true (preserving common_dir_hash and forcing owner confirmation on physical checks).
func boundRevokedScopesBytes(scopes []RevokedScope) []RevokedScope {
	raw, err := json.Marshal(scopes)
	if err != nil || len(raw) <= MaxRevokedScopesBytes {
		return scopes
	}
	out := slices.Clone(scopes)
	for len(raw) > MaxRevokedScopesBytes {
		longestIdx, longestLen := -1, 0
		for i, sc := range out {
			if !sc.overflowed && len(sc.resolvedCwd) > longestLen {
				longestIdx, longestLen = i, len(sc.resolvedCwd)
			}
		}
		if longestIdx < 0 {
			break
		}
		out[longestIdx].resolvedCwd = ""
		out[longestIdx].overflowed = true
		raw, err = json.Marshal(out)
		if err != nil {
			break
		}
	}
	return out
}

// BuildActiveDirScopes converts active directory grants (and their saved or freshly read verified identities)
// into projected RevokedScopes for capacity reservation.
func BuildActiveDirScopes(inputs []RevokedScopeInput, read func(machine, dir string) (proto.RepositoryIdentity, bool)) []RevokedScope {
	out := make([]RevokedScope, 0, len(inputs))
	for _, in := range inputs {
		id := in.savedIdentity
		if id != nil && !ValidCapturedIdentity(*id) {
			id = nil
		}
		if id == nil && read != nil {
			if got, ok := read(in.machine, in.directory); ok && ValidCapturedIdentity(got) {
				cp := got
				id = &cp
			}
		}
		if sc, ok := NewRevokedScope(in.machine, in.directory, id); ok {
			out = append(out, sc)
		}
	}
	return out
}

// VerifyAndApplyStandingApproval re-validates every newly added directory grant's live identity against
// its previewed identity (returning errStale on drift or offline-to-revoked resolution), freezes that
// single verified coordinate map for updating revoked scopes, and enforces capacity on additions.
func VerifyAndApplyStandingApproval(
	beforeRevoked []RevokedScope,
	removed []RevokedScopeInput,
	added []RevokedScopeInput,
	active []RevokedScopeInput,
	clearRevoked bool,
	removeRevoked []RevokedScopeSelector,
	read func(machine, dir string) (proto.RepositoryIdentity, bool),
	errStale error,
) ([]RevokedScope, error) {
	addedIDs := map[[2]string]proto.RepositoryIdentity{}
	addedPairs := make([][2]string, 0, len(added))
	for _, g := range added {
		addedPairs = append(addedPairs, [2]string{g.machine, g.directory})
		liveID, liveOK := read(g.machine, g.directory)
		liveOK = liveOK && ValidCapturedIdentity(liveID)
		if g.savedIdentity != nil {
			if !liveOK || !SameVerifiedIdentity(*g.savedIdentity, liveID) {
				return nil, fmt.Errorf("%w: standing authorization target %s:%s changed during approval", errStale, g.machine, g.directory)
			}
			addedIDs[[2]string{g.machine, g.directory}] = *g.savedIdentity
		} else if liveOK && MatchRevokedScopes(beforeRevoked, g.machine, []string{g.directory}, func(d string) (proto.RepositoryIdentity, bool) { return read(g.machine, d) }) != ScopeNoMatch {
			return nil, fmt.Errorf("%w: standing authorization target %s:%s resolved after offline preview", errStale, g.machine, g.directory)
		}
	}
	frozenRead := func(machine, dir string) (proto.RepositoryIdentity, bool) {
		if id, ok := addedIDs[[2]string{machine, dir}]; ok {
			return id, true
		}
		return read(machine, dir)
	}
	baseRevoked := beforeRevoked
	if clearRevoked {
		baseRevoked = nil
	} else if len(removeRevoked) > 0 {
		baseRevoked, _ = RemoveRevokedScopes(baseRevoked, removeRevoked)
	}
	nextRevoked := UpdateRevokedScopesWithSnapshots(baseRevoked, removed, addedPairs, frozenRead)
	if len(addedPairs) > 0 {
		if err := CheckRevokedScopeCapacity(nextRevoked, BuildActiveDirScopes(active, frozenRead)); err != nil {
			return nil, err
		}
	}
	return nextRevoked, nil
}

// CheckRevokedScopeCapacity reserves both entry count and serialized byte budget (including compact
// repository identities) for revoking all active directory grants within the bounded history.
// Callers invoke this only when adding new directory grants, never on revocation.
func CheckRevokedScopeCapacity(revoked []RevokedScope, activeDirScopes []RevokedScope) error {
	combined := make([]RevokedScope, 0, len(revoked)+len(activeDirScopes))
	combined = append(combined, revoked...)
	combined = append(combined, activeDirScopes...)
	raw, err := json.Marshal(combined)
	if err != nil {
		return err
	}
	projectedBytes := len(raw)
	for _, sc := range activeDirScopes {
		if !sc.hasIdentity {
			// Reserve compact identity overhead (resolved_cwd + 43B common_dir_hash + JSON keys) if offline at grant time.
			projectedBytes += len(sc.directory) + 180
		}
	}
	if len(combined) > MaxRevokedScopes || projectedBytes > MaxRevokedScopesBytes {
		return fmt.Errorf(
			"standing authorization revocation history is at capacity (%d revoked + %d active reserved, %d/%d projected bytes); reapprove an existing revoked directory, selectively clear resolved entries via remove_revoked_scopes, or pass clear_revoked_scopes: true before adding new directory authorizations",
			len(revoked), len(activeDirScopes), projectedBytes, MaxRevokedScopesBytes,
		)
	}
	return nil
}

// ScopeMatchesIdentity reports whether a verified task repository identity falls inside a verified grant identity.
func ScopeMatchesIdentity(grant, task proto.RepositoryIdentity) bool {
	if !validRepoIdentity(grant) || !validRepoIdentity(task) {
		return false
	}
	if !grant.IsRepo {
		return standingDirContains(grant.Cwd, task.Cwd)
	}
	if !task.IsRepo || grant.CommonDir != task.CommonDir {
		return false
	}
	return standingDirContains(path.Clean(task.Root+strings.TrimPrefix(grant.Cwd, grant.Root)), task.Cwd)
}

func standingDirContains(scope, cwd string) bool {
	return scope == cwd || strings.HasPrefix(cwd, scope+"/")
}

func hasParentSegment(dir string) bool {
	return dir == ".." || strings.HasPrefix(dir, "../") || strings.Contains(dir, "/../") || strings.HasSuffix(dir, "/..")
}

// MatchRevokedScopes tests targetPaths on machine against scopes using three-state semantics:
//   - ScopeNoMatch when machine has no revoked scopes or every target path is proven disjoint;
//   - ScopeMatch when any target path matches a revoked scope (exact, physical subtree, or linked worktree);
//   - ScopeUnknown when machine has at least one revoked scope and any required target path is missing or
//     any target or scope identity cannot be verified.
func MatchRevokedScopes(scopes []RevokedScope, machine string, targetPaths []string, readIdentity func(dir string) (proto.RepositoryIdentity, bool)) ScopeMatchState {
	state, _ := MatchedRevokedScopeKeys(scopes, machine, targetPaths, readIdentity)
	return state
}

// MatchedRevokedScopeKeys performs the same three-state check as MatchRevokedScopes and additionally returns
// the deterministic scope keys of every revoked scope (and unverified target path) that matched or forced
// ScopeUnknown for targetPaths.
func MatchedRevokedScopeKeys(scopes []RevokedScope, machine string, targetPaths []string, readIdentity func(dir string) (proto.RepositoryIdentity, bool)) (ScopeMatchState, []string) {
	return MatchedRevokedScopeKeysWith(scopes, nil, machine, targetPaths, readIdentity)
}

// MatchedRevokedScopeKeysWith runs the three-state check against scopes while exempting only exact unverified
// target paths whose UnverifiedTargetKey appears in confirmed (and remains unreadable/unverified).
func MatchedRevokedScopeKeysWith(scopes []RevokedScope, confirmed []string, machine string, targetPaths []string, readIdentity func(dir string) (proto.RepositoryIdentity, bool)) (ScopeMatchState, []string) {
	var onMachine []RevokedScope
	for _, sc := range scopes {
		if sc.machine == machine {
			onMachine = append(onMachine, sc)
		}
	}
	if len(onMachine) == 0 {
		return ScopeNoMatch, nil
	}
	if len(targetPaths) == 0 {
		if pk := UnverifiedTargetKey(machine, ""); !slices.Contains(confirmed, pk) {
			return ScopeUnknown, []string{pk}
		}
		return ScopeNoMatch, nil
	}
	type cachedID struct {
		id proto.RepositoryIdentity
		ok bool
	}
	cache := map[string]cachedID{}
	lookup := func(dir string) (proto.RepositoryIdentity, bool) {
		if c, seen := cache[dir]; seen {
			return c.id, c.ok
		}
		if readIdentity == nil {
			return proto.RepositoryIdentity{}, false
		}
		id, ok := readIdentity(dir)
		cache[dir] = cachedID{id: id, ok: ok}
		return id, ok
	}
	seenPaths := map[string]bool{}
	seenKeys := map[string]bool{}
	var matchedKeys []string
	addKeyStr := func(k string) {
		if !seenKeys[k] {
			seenKeys[k] = true
			matchedKeys = append(matchedKeys, k)
		}
	}
	addKey := func(sc RevokedScope) { addKeyStr(sc.Key()) }
	matched, unknown := false, false
	addUnverified := func(dir string) {
		if pk := UnverifiedTargetKey(machine, dir); !slices.Contains(confirmed, pk) {
			unknown = true
			addKeyStr(pk)
		}
	}
	for _, rawDir := range targetPaths {
		if rawDir == "" {
			addUnverified("")
			continue
		}
		if seenPaths[rawDir] {
			continue
		}
		seenPaths[rawDir] = true
		if !path.IsAbs(rawDir) || strings.Contains(rawDir, "\\") {
			addUnverified(rawDir)
			continue
		}
		if !hasParentSegment(rawDir) {
			cleaned := path.Clean(rawDir)
			for _, sc := range onMachine {
				if !sc.identityOnly && (rawDir == sc.directory || cleaned == sc.directory) {
					matched = true
					addKey(sc)
				}
			}
		}
		taskID, taskOK := lookup(rawDir)
		if !taskOK || !validRepoIdentity(taskID) {
			addUnverified(rawDir)
			continue
		}
		for _, sc := range onMachine {
			if !sc.validSnapshot() {
				// Never re-resolve today's alias path as yesterday's revoked identity: require confirmation/reconciliation.
				unknown = true
				addKey(sc)
				continue
			}
			hit := false
			if !sc.overflowed && sc.resolvedCwd != "" && standingDirContains(sc.resolvedCwd, taskID.Cwd) {
				hit = true
			}
			if sc.isRepo && taskID.IsRepo && sc.commonDirHash != "" && commonDirDigest(taskID.CommonDir) == sc.commonDirHash &&
				repoRelCovers(sc.repoRel, strings.TrimPrefix(taskID.Cwd, taskID.Root)) {
				hit = true
			}
			if hit {
				matched = true
				addKey(sc)
				continue
			}
			// Byte-overflowed snapshots or legacy nodes without NonRepoVerified cannot prove disjointness.
			if sc.overflowed || (sc.isRepo && !taskID.IsRepo && !taskID.NonRepoVerified) {
				unknown = true
				addKey(sc)
			}
		}
	}
	if matched {
		return ScopeMatch, matchedKeys
	}
	if unknown {
		return ScopeUnknown, matchedKeys
	}
	return ScopeNoMatch, nil
}

// ValidStandingDirectory reports whether dir is a specific absolute directory without wildcards.
func ValidStandingDirectory(dir string) bool {
	return path.IsAbs(dir) && dir == path.Clean(dir) && dir != "/" &&
		strings.Count(dir, "/") >= 2 && !strings.ContainsAny(dir, "*?[]{}\\\n\r\x00")
}

// CheckStandingGrantFields validates the machine/directory scope (when not a message grant) and the shared
// actions, conditions, quote and source fields of a standing authorization.
func CheckStandingGrantFields(isMessage bool, machineID, directory string, actions, conditions []string, quote, source string) error {
	if !isMessage {
		if machineID == "" || strings.TrimSpace(machineID) != machineID ||
			len(machineID) > 200 || strings.ContainsAny(machineID, "*?/\\\n\r\x00") {
			return errors.New("machine_id must name one computer")
		}
		if !ValidStandingDirectory(directory) || len(directory) > 2000 {
			return errors.New("directory must be a specific absolute directory without wildcards")
		}
	}
	if len(actions) == 0 || len(actions) > 7 {
		return errors.New("actions must contain one or more supported actions")
	}
	seen := map[string]bool{}
	for _, action := range actions {
		if !slices.Contains([]string{"merge", "push", "deploy-test", "deploy-production", "send", "delete", "spend"}, action) || seen[action] {
			return fmt.Errorf("unsupported or duplicate action %q", action)
		}
		seen[action] = true
	}
	if len(conditions) > 20 {
		return errors.New("at most 20 conditions are allowed")
	}
	for _, condition := range conditions {
		if strings.TrimSpace(condition) == "" || utf8.RuneCountInString(condition) > 1000 {
			return errors.New("conditions must contain 1–1000 characters")
		}
	}
	if strings.TrimSpace(quote) == "" || utf8.RuneCountInString(quote) > 4000 ||
		strings.TrimSpace(source) == "" || utf8.RuneCountInString(source) > 1000 {
		return errors.New("quote (1–4000 characters) and source (1–1000 characters) are required")
	}
	return nil
}

// StandingGrantDecisionClass folds one newly added or modified standing authorization into class.
func StandingGrantDecisionClass(class proto.DecisionClass, isMessage, reversible bool, actions []string) proto.DecisionClass {
	if isMessage {
		class = proto.HigherDecisionClass(class, proto.DecisionOutward)
	}
	if !reversible {
		class = proto.HigherDecisionClass(class, proto.DecisionIrreversible)
	}
	for _, act := range actions {
		if c := proto.ConnectorVerbDecisionClass(connector.WriteVerb(act)); c.Valid() {
			class = proto.HigherDecisionClass(class, c)
		} else if c := proto.ConnectorVerbDecisionClass(act); c.Valid() {
			class = proto.HigherDecisionClass(class, c)
		}
	}
	return class
}
