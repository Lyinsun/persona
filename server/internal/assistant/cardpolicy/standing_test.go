package cardpolicy

import (
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestRevokedStandingScopesThreeState(t *testing.T) {
	appID := proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: "/real/app", Root: "/real/app", CommonDir: "/real/app/.git"}
	wtID := proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: "/wt/app/sub", Root: "/wt/app", CommonDir: "/real/app/.git"}
	otherID := proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: "/real/other", Root: "/real/other", CommonDir: "/real/other/.git"}

	sc, ok := NewRevokedScope("box", "/code/app", &appID)
	if !ok {
		t.Fatal("expected valid revoked scope")
	}
	scopes := AppendRevokedScope(nil, sc)
	// Round-trip JSON through Postgres jsonb representation.
	raw, err := json.Marshal(scopes)
	if err != nil {
		t.Fatal(err)
	}
	var loaded []RevokedScope
	if err := json.Unmarshal(raw, &loaded); err != nil || len(loaded) != 1 {
		t.Fatalf("unmarshal revoked scopes: %+v %v", loaded, err)
	}

	read := func(dir string) (proto.RepositoryIdentity, bool) {
		switch dir {
		case "/wt/app/sub":
			return wtID, true
		case "/code/other":
			return otherID, true
		default:
			return proto.RepositoryIdentity{}, false
		}
	}
	if got := MatchRevokedScopes(loaded, "box", []string{"/code/app"}, read); got != ScopeMatch {
		t.Fatalf("exact match = %v, want ScopeMatch", got)
	}
	if got := MatchRevokedScopes(loaded, "box", []string{"/wt/app/sub"}, read); got != ScopeMatch {
		t.Fatalf("linked worktree match = %v, want ScopeMatch", got)
	}
	if got := MatchRevokedScopes(loaded, "box", []string{"/code/other"}, read); got != ScopeNoMatch {
		t.Fatalf("disjoint repo = %v, want ScopeNoMatch", got)
	}
	if got := MatchRevokedScopes(loaded, "box", []string{"/code/other", "/wt/app/sub"}, read); got != ScopeMatch {
		t.Fatalf("multi-repo container with one revoked repo = %v, want ScopeMatch", got)
	}
	if got := MatchRevokedScopes(loaded, "box", []string{"/code/unknown"}, read); got != ScopeUnknown {
		t.Fatalf("unverifiable path on machine with revocation = %v, want ScopeUnknown", got)
	}
	// Machine with no revocations does not call readIdentity and returns ScopeNoMatch.
	called := false
	if got := MatchRevokedScopes(loaded, "other-box", []string{"/code/unknown"}, func(string) (proto.RepositoryIdentity, bool) {
		called = true
		return proto.RepositoryIdentity{}, false
	}); got != ScopeNoMatch || called {
		t.Fatalf("unrelated machine = %v (called=%v), want ScopeNoMatch without RPC", got, called)
	}

	// Narrower subdirectory regrant does NOT clear a repo-root revocation; equal-scope linked worktree regrant DOES clear it.
	if kept := ClearRegrantedScope(loaded, "box", "/wt/app/sub", &wtID); len(kept) != 1 {
		t.Fatalf("narrower regrant cleared root revocation: %+v", kept)
	}
	// Moved symlink regrant with a DIFFERENT physical identity must NOT silently clear the prior physical denial.
	movedLinkID := proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: "/real/other", Root: "/real/other", CommonDir: "/real/other/.git"}
	if kept := ClearRegrantedScope(loaded, "box", "/code/app", &movedLinkID); len(kept) != 1 {
		t.Fatalf("repointed symlink with different physical identity cleared prior revocation: %+v", kept)
	}
	wtRootID := proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: "/wt/app", Root: "/wt/app", CommonDir: "/real/app/.git"}
	if cleared := ClearRegrantedScope(loaded, "box", "/wt/app", &wtRootID); len(cleared) != 0 {
		t.Fatalf("regrant did not clear revoked scope: %+v", cleared)
	}

	// Physical containment is preserved even when .git is moved aside (task reports IsRepo: false inside revoked repo root).
	movedGitChild := proto.RepositoryIdentity{Version: 1, IsRepo: false, Cwd: "/real/app/sub"}
	if got := MatchRevokedScopes(loaded, "box", []string{"/alias/app-sub"}, func(string) (proto.RepositoryIdentity, bool) {
		return movedGitChild, true
	}); got != ScopeMatch {
		t.Fatalf("physical child after .git moved aside = %v, want ScopeMatch", got)
	}
	// Independent sibling clone and same-prefix sibling remain ScopeNoMatch.
	siblingClone := proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: "/real/app-clone", Root: "/real/app-clone", CommonDir: "/real/app-clone/.git"}
	if got := MatchRevokedScopes(loaded, "box", []string{"/real/app-clone"}, func(string) (proto.RepositoryIdentity, bool) {
		return siblingClone, true
	}); got != ScopeNoMatch {
		t.Fatalf("independent sibling clone = %v, want ScopeNoMatch", got)
	}
	// Missing required path on a machine with revocations returns ScopeUnknown (never skipped).
	if got := MatchRevokedScopes(loaded, "box", []string{""}, read); got != ScopeUnknown {
		t.Fatalf("empty required path on revoked machine = %v, want ScopeUnknown", got)
	}
	if got := MatchRevokedScopes(loaded, "box", nil, read); got != ScopeUnknown {
		t.Fatalf("no target paths on revoked machine = %v, want ScopeUnknown", got)
	}
	// Invalid repository identity (cwd outside root) fails closed as ScopeUnknown.
	badID := proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: "/outside", Root: "/real/other", CommonDir: "/real/other/.git"}
	if got := MatchRevokedScopes(loaded, "box", []string{"/outside"}, func(string) (proto.RepositoryIdentity, bool) {
		return badID, true
	}); got != ScopeUnknown {
		t.Fatalf("inconsistent repo identity = %v, want ScopeUnknown", got)
	}
	// Same-edit replacement of identical (machine, dir) produces no false revocation even when offline (read == nil).
	if updated := UpdateRevokedScopes(nil, [][2]string{{"box", "/code/app"}}, [][2]string{{"box", "/code/app"}}, nil); len(updated) != 0 {
		t.Fatalf("same-edit replacement left false revocation: %+v", updated)
	}
	// Verified compaction subsumes narrower revoked scopes when a broader parent is revoked.
	subID := proto.RepositoryIdentity{Version: 1, IsRepo: true, Cwd: "/real/app/sub", Root: "/real/app", CommonDir: "/real/app/.git"}
	subScope, _ := NewRevokedScope("box", "/code/app/sub", &subID)
	compacted := AppendRevokedScope(AppendRevokedScope(nil, subScope), sc)
	if len(compacted) != 1 {
		t.Fatalf("expected broader scope to compact narrower scope, got %d: %+v", len(compacted), compacted)
	}
	// Capacity bound rejects additions past MaxRevokedScopes.
	extraScope, _ := NewRevokedScope("box", "/code/extra", &otherID)
	if err := CheckRevokedScopeCapacity(make([]RevokedScope, MaxRevokedScopes), []RevokedScope{extraScope}); err == nil {
		t.Fatal("expected capacity error when revoked + active exceeds MaxRevokedScopes")
	}
	// Legacy node returning IsRepo=false without NonRepoVerified fails closed as ScopeUnknown when repo revocation exists.
	legacyNonRepo := proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: false, Cwd: "/wt/broken"}
	if got := MatchRevokedScopes(loaded, "box", []string{"/wt/broken"}, func(string) (proto.RepositoryIdentity, bool) {
		return legacyNonRepo, true
	}); got != ScopeUnknown {
		t.Fatalf("legacy ambiguous non-repo = %v, want ScopeUnknown", got)
	}
	verifiedNonRepo := proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: false, NonRepoVerified: true, Cwd: "/tmp/plain"}
	if got := MatchRevokedScopes(loaded, "box", []string{"/tmp/plain"}, func(string) (proto.RepositoryIdentity, bool) {
		return verifiedNonRepo, true
	}); got != ScopeNoMatch {
		t.Fatalf("verified disjoint non-repo = %v, want ScopeNoMatch", got)
	}
	// Non-Git parent revocation/regrant must NOT compact or clear a child Git repo's linked-worktree denial.
	parentNonGit := proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: false, NonRepoVerified: true, Cwd: "/real"}
	parentScope, _ := NewRevokedScope("box", "/real", &parentNonGit)
	if kept := AppendRevokedScope(loaded, parentScope); len(kept) != 2 {
		t.Fatalf("non-Git parent compacted child Git repo revocation: %+v", kept)
	}
	if kept := ClearRegrantedScope(loaded, "box", "/real", &parentNonGit); len(kept) != 1 {
		t.Fatalf("non-Git parent regrant cleared child Git repo revocation: %+v", kept)
	}
	// Repointed alias under same spelling preserves both distinct identities.
	aliasA, _ := NewRevokedScope("box", "/code/current", &appID)
	aliasB, _ := NewRevokedScope("box", "/code/current", &otherID)
	if both := AppendRevokedScope(AppendRevokedScope(nil, aliasA), aliasB); len(both) != 2 {
		t.Fatalf("repointed alias overwrote prior identity: %+v", both)
	} else if rem, gone := RemoveRevokedScopes(both, []RevokedScopeSelector{NewRevokedScopeSelector("box", "/code/current", "/real/other")}); len(rem) != 1 || len(gone) != 1 {
		t.Fatalf("selective RemoveRevokedScopes failed: rem=%+v gone=%+v", rem, gone)
	}
	// Unresolved identity-less revocation never re-resolves today's alias to prove disjointness.
	noIDScope, _ := NewRevokedScope("box", "/code/current", nil)
	if got := MatchRevokedScopes([]RevokedScope{noIDScope}, "box", []string{"/code/other"}, read); got != ScopeUnknown {
		t.Fatalf("unresolved identity-less revocation = %v, want ScopeUnknown", got)
	}
	// Scope keys remain deterministic across JSON round-trip and filter only confirmed scopes.
	scOther, _ := NewRevokedScope("box", "/code/other", &otherID)
	both := []RevokedScope{loaded[0], scOther}
	state, matchedKeys := MatchedRevokedScopeKeys(both, "box", []string{"/code/app"}, read)
	wantKeys := []string{loaded[0].Key(), UnverifiedTargetKey("box", "/code/app")}
	if state != ScopeMatch || len(matchedKeys) != len(wantKeys) || matchedKeys[0] != wantKeys[0] || matchedKeys[1] != wantKeys[1] {
		t.Fatalf("MatchedRevokedScopeKeys(/code/app) = (%v, %v), want (ScopeMatch, %v)", state, matchedKeys, wantKeys)
	}
	filtered := FilterRevokedScopes(both, matchedKeys)
	if len(filtered) != 1 || filtered[0].Key() != scOther.Key() {
		t.Fatalf("FilterRevokedScopes kept %+v, want only scOther", filtered)
	}
	if got := MatchRevokedScopes(filtered, "box", []string{"/wt/app/sub"}, read); got != ScopeNoMatch {
		t.Fatalf("confirmed repo worktree after filtering = %v, want ScopeNoMatch", got)
	}
	if got := MatchRevokedScopes(filtered, "box", []string{"/code/other"}, read); got != ScopeMatch {
		t.Fatalf("unconfirmed revoked repo B after filtering = %v, want ScopeMatch", got)
	}
	// Unreadable target paths record exact-path ut_ keys: owner confirmation exempts only that exact
	// still-unreadable path, never a drifted path and never a path whose identity later becomes readable.
	unreadableState, unreadableKeys := MatchedRevokedScopeKeysWith(both, nil, "box", []string{"/code/tools"}, read)
	wantToolKey := UnverifiedTargetKey("box", "/code/tools")
	if unreadableState != ScopeUnknown || len(unreadableKeys) != 1 || unreadableKeys[0] != wantToolKey {
		t.Fatalf("unreadable target = (%v, %v), want (ScopeUnknown, [%s])", unreadableState, unreadableKeys, wantToolKey)
	}
	if got, _ := MatchedRevokedScopeKeysWith(both, unreadableKeys, "box", []string{"/code/tools"}, read); got != ScopeNoMatch {
		t.Fatalf("confirmed exact unreadable target = %v, want ScopeNoMatch", got)
	}
	if got, keys := MatchedRevokedScopeKeysWith(both, unreadableKeys, "box", []string{"/code/tools2"}, read); got != ScopeUnknown || len(keys) != 1 || keys[0] != UnverifiedTargetKey("box", "/code/tools2") {
		t.Fatalf("drifted unreadable target = (%v, %v), want ScopeUnknown with new ut_ key", got, keys)
	}
	if got, _ := MatchedRevokedScopeKeysWith(both, unreadableKeys, "box", []string{"/code/tools"}, func(string) (proto.RepositoryIdentity, bool) {
		return appID, true
	}); got != ScopeMatch {
		t.Fatalf("previously unreadable path resolving to revoked repo = %v, want ScopeMatch", got)
	}
	if got, emptyKeys := MatchedRevokedScopeKeysWith(both, nil, "box", nil, read); got != ScopeUnknown || len(emptyKeys) != 1 || emptyKeys[0] != UnverifiedTargetKey("box", "") {
		t.Fatalf("empty target paths = (%v, %v), want ScopeUnknown with empty-path ut_ key", got, emptyKeys)
	} else if got2, _ := MatchedRevokedScopeKeysWith(both, emptyKeys, "box", nil, read); got2 != ScopeNoMatch {
		t.Fatalf("confirmed empty target paths = %v, want ScopeNoMatch", got2)
	}
	// Online same-edit repoint records the previous identity as identity-only so the re-granted alias path
	// (now pointing to B) does not false-match by directory string while A's identity remains blocked.
	repointedRevoked := UpdateRevokedScopesWithSnapshots(nil, []RevokedScopeInput{NewRevokedScopeInput("box", "/code/app", &appID)}, [][2]string{{"box", "/code/app"}}, func(string, string) (proto.RepositoryIdentity, bool) {
		return otherID, true
	})
	if len(repointedRevoked) != 1 {
		t.Fatalf("repointed same-edit revoked = %+v, want 1", repointedRevoked)
	}
	if got := MatchRevokedScopes(repointedRevoked, "box", []string{"/code/app"}, func(string) (proto.RepositoryIdentity, bool) {
		return otherID, true
	}); got != ScopeNoMatch {
		t.Fatalf("re-granted alias pointing to B = %v, want ScopeNoMatch", got)
	}
	if got := MatchRevokedScopes(repointedRevoked, "box", []string{"/wt/app/sub"}, read); got != ScopeMatch {
		t.Fatalf("prior repointed repo A worktree = %v, want ScopeMatch", got)
	}
	// Same-edit replacement of identical (machine, dir) while offline produces no false revocation even with a saved identity.
	offlineRead := func(string, string) (proto.RepositoryIdentity, bool) { return proto.RepositoryIdentity{}, false }
	if updated := UpdateRevokedScopesWithSnapshots(nil, []RevokedScopeInput{NewRevokedScopeInput("box", "/code/app", &appID)}, [][2]string{{"box", "/code/app"}}, offlineRead); len(updated) != 0 {
		t.Fatalf("offline same-edit replacement left false revocation: %+v", updated)
	}
	if carried := CarryForwardGrantIdentity("box", "/code/app", []RevokedScopeInput{NewRevokedScopeInput("box", "/code/app", &appID)}, offlineRead); carried == nil || !SameVerifiedIdentity(*carried, appID) {
		t.Fatalf("CarryForwardGrantIdentity offline = %+v, want appID", carried)
	}
	// Legacy node non-repo revocation without a saved identity scopes to that directory only, not the whole machine.
	legacyNotes := proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: false, Cwd: "/home/example/notes"}
	legacyRevoked := UpdateRevokedScopesWithSnapshots(nil, []RevokedScopeInput{NewRevokedScopeInput("box", "/home/example/notes", nil)}, nil, func(string, string) (proto.RepositoryIdentity, bool) {
		return legacyNotes, true
	})
	if len(legacyRevoked) != 1 {
		t.Fatalf("legacy non-repo revoked = %+v, want 1", legacyRevoked)
	}
	if got := MatchRevokedScopes(legacyRevoked, "box", []string{"/home/example/notes/sub"}, func(string) (proto.RepositoryIdentity, bool) {
		return proto.RepositoryIdentity{Version: 1, PathResolved: true, IsRepo: false, Cwd: "/home/example/notes/sub"}, true
	}); got != ScopeMatch {
		t.Fatalf("legacy non-repo child = %v, want ScopeMatch", got)
	}
	if got := MatchRevokedScopes(legacyRevoked, "box", []string{"/code/other"}, read); got != ScopeNoMatch {
		t.Fatalf("unrelated repo after legacy non-repo revocation = %v, want ScopeNoMatch", got)
	}
}

func TestCheckStandingGrantFieldsRejectsInvalidInputs(t *testing.T) {
	for _, dir := range []string{"/", "/code", "~/code/example", "relative/path", "/code/*", "/code/app/../other", "/code/example/"} {
		if err := CheckStandingGrantFields(false, "box", dir, []string{"merge"}, nil, "quote", "main"); err == nil {
			t.Errorf("broad/ambiguous directory accepted: %q", dir)
		}
	}
	for _, tc := range []struct {
		name, machine, quote, source string
		actions                      []string
	}{
		{"machine", "", "quote", "main", []string{"merge"}},
		{"actions", "box", "quote", "main", []string{"all"}},
		{"quote", "box", "", "main", []string{"merge"}},
		{"source", "box", "quote", "", []string{"merge"}},
	} {
		if err := CheckStandingGrantFields(false, tc.machine, "/code/example", tc.actions, nil, tc.quote, tc.source); err == nil {
			t.Errorf("invalid %s accepted", tc.name)
		}
	}
}
