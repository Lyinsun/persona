package db

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/nwverse/persona/server/internal/extwire"
)

func TestWebBundleConsentMigration(t *testing.T) {
	ctx := t.Context()
	database, err := Attach(ctx, freshDatabase(t), HubSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.migrateFrom(ctx, buildOf(t, func(version int64) bool { return version < 20261213181023 }, nil)); err != nil {
		t.Fatal(err)
	}
	_, err = database.pool.Exec(ctx, `INSERT INTO web_bundle_reviews VALUES
		('receipt','owner','manager','install','ext','page','activation','digest','static','[]','','job','machine','session','run','PASS','ok','[]','',now());
		INSERT INTO web_bundle_grants VALUES ('old','owner','manager','install','ext','page','activation','digest','receipt','device','rev',now(),now())`)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.migrateFrom(ctx, buildOf(t, func(version int64) bool { return version <= 20261213181023 }, nil)); err != nil {
		t.Fatal(err)
	}
	var revoked bool
	if err := database.pool.QueryRow(ctx, `SELECT c.revoked_at IS NOT NULL FROM web_bundle_grants g
		JOIN web_bundle_consents c USING (owner,manager,install_id,extension_id,page_id) WHERE g.receipt_id='receipt'`).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("lost historical receipt or revocation: %v", err)
	}
	_, err = database.pool.Exec(ctx, `UPDATE web_bundle_grants SET receipt_id='missing' WHERE id='old'`)
	var violation *pgconn.PgError
	if !errors.As(err, &violation) || violation.Code != "23503" {
		t.Fatalf("missing receipt foreign key: %v", err)
	}
}

// A page whose grants were all revoked before the consent table existed is backfilled without a digest or provenance.
// It must read as disabled and take a fresh authorization, not fail.
func TestWebBundleConsentMigratedRevocation(t *testing.T) {
	ctx := t.Context()
	database, err := Attach(ctx, freshDatabase(t), HubSet)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.migrateFrom(ctx, buildOf(t, func(version int64) bool { return version < 20261213181023 }, nil)); err != nil {
		t.Fatal(err)
	}
	owner := webBundleDevice(t, database, "owner-device", true)
	page := webBundleSnapshot(owner.OwnerSubject, "assistant")
	page.Provenance = extwire.WebBundleOfficialSigned
	id := page.Identity
	if _, err = database.pool.Exec(ctx, `INSERT INTO web_bundle_reviews
		SELECT 'receipt',$1,$2,$3,$4,$5,'retired',$6,'privileged','["preview"]',$7,'job','machine','session','run','PASS','ok','[]','',now()`,
		id.Owner, id.Manager, id.InstallID, id.ExtensionID, id.PageID, page.Digest, page.BackendArtifactDigest); err != nil {
		t.Fatal(err)
	}
	if _, err = database.pool.Exec(ctx, `INSERT INTO web_bundle_grants
		SELECT 'old',owner,manager,install_id,extension_id,page_id,activation_id,digest_d,receipt_id,$1,'revision',now(),now() FROM web_bundle_reviews`,
		owner.CredentialID); err != nil {
		t.Fatal(err)
	}
	if err := database.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	disabled, err := webBundleCommand(database, owner, page, extwire.PageSnapshotActivation{}, extwire.WebBundleQuery)
	if err != nil || !disabled.Status.Revoked || disabled.Status.Grant != nil {
		t.Fatalf("migrated revocation: %+v, %v", disabled.Status, err)
	}
	enabled, _, err := database.WebBundleOwnerCommand(ctx, owner, id.PageSnapshotRef, &page, extwire.WebBundleAuthorize, disabled.Status.WebBundleIntent)
	if err != nil || enabled.Status.Grant == nil || enabled.Status.Revoked {
		t.Fatalf("fresh authorization after a migrated revocation: %+v, %v", enabled.Status, err)
	}
}

// The owner clicks Disable on a view an automatic upgrade has just replaced. The click still has to stick.
func TestWebBundleStaleRevokeStillDisables(t *testing.T) {
	database := open(t)
	owner := webBundleDevice(t, database, "owner-device", true)
	page := webBundleSnapshot(owner.OwnerSubject, "assistant")
	page.Provenance = extwire.WebBundleOfficialSigned
	seen, err := webBundleCommand(database, owner, page, extwire.PageSnapshotActivation{}, extwire.WebBundleQuery)
	if err != nil || seen.Status.Grant == nil {
		t.Fatalf("official page: %+v, %v", seen.Status, err)
	}
	stale := seen.Status.WebBundleIntent
	page.Digest = extwire.PageDigest(strings.Repeat("b", 64))
	if _, _, err := database.WebBundleOwnerCommand(t.Context(), owner, page.Identity.PageSnapshotRef, &page, extwire.WebBundleAuthorize, stale); !errors.Is(err, ErrWebBundleStale) {
		t.Fatalf("a stale authorize must be refused: %v", err)
	}
	upgraded, err := webBundleCommand(database, owner, page, extwire.PageSnapshotActivation{}, extwire.WebBundleQuery)
	if err != nil || upgraded.Status.Grant == nil {
		t.Fatalf("upgraded page: %+v, %v", upgraded.Status, err)
	}
	reply, revoked, err := database.WebBundleOwnerCommand(t.Context(), owner, page.Identity.PageSnapshotRef, &page, extwire.WebBundleRevoke, stale)
	if err != nil || revoked != upgraded.Status.Grant.ID || !reply.Status.Revoked || reply.Status.Grant != nil {
		t.Fatalf("stale revoke: %+v, revoked %q, %v", reply.Status, revoked, err)
	}
	after, err := webBundleCommand(database, owner, page, extwire.PageSnapshotActivation{}, extwire.WebBundleQuery)
	if err != nil || !after.Status.Revoked || after.Status.Grant != nil {
		t.Fatalf("the page came back after Disable: %+v, %v", after.Status, err)
	}

	// Disable can also be the first call to see the new package. It then retires the old grant itself, and must report it
	// so that other open devices are told.
	again, _, err := database.WebBundleOwnerCommand(t.Context(), owner, page.Identity.PageSnapshotRef, &page, extwire.WebBundleAuthorize, after.Status.WebBundleIntent)
	if err != nil || again.Status.Grant == nil {
		t.Fatalf("authorize again: %+v, %v", again.Status, err)
	}
	page.Digest = extwire.PageDigest(strings.Repeat("c", 64))
	reply, revoked, err = database.WebBundleOwnerCommand(t.Context(), owner, page.Identity.PageSnapshotRef, &page, extwire.WebBundleRevoke, again.Status.WebBundleIntent)
	if err != nil || revoked != again.Status.Grant.ID || !reply.Status.Revoked {
		t.Fatalf("the retired grant was not reported: %+v, revoked %q, %v", reply.Status, revoked, err)
	}
}

func TestWebBundleConsentSurvivesReplacementAndRevocation(t *testing.T) {
	for _, source := range []extwire.WebBundleProvenance{extwire.WebBundleOfficialSigned, extwire.WebBundleThirdPartySigned, extwire.WebBundleUnsigned} {
		t.Run(string(source), func(t *testing.T) {
			database := open(t)
			owner := webBundleDevice(t, database, "owner-device", true)
			page := webBundleSnapshot(owner.OwnerSubject, "assistant")
			page.Provenance = source
			var intent extwire.WebBundleIntent
			command := func(op extwire.WebBundleOperation, want extwire.WebBundleAvailability) extwire.WebBundleStatus {
				t.Helper()
				reply, _, err := database.WebBundleOwnerCommand(t.Context(), owner, page.Identity.PageSnapshotRef, &page, op, intent)
				status := reply.Status
				if err != nil || status.State != want || status.Provenance != page.Provenance || (status.Grant != nil) != (want == extwire.WebBundleEnabled) {
					t.Fatalf("%s: want %s, got %+v, %v", op, want, status, err)
				}
				intent = status.WebBundleIntent
				return status
			}
			if source != extwire.WebBundleOfficialSigned {
				command(extwire.WebBundleQuery, extwire.WebBundlePendingOwner)
				command(extwire.WebBundleAuthorize, extwire.WebBundleEnabled)
			}
			first := command(extwire.WebBundleQuery, extwire.WebBundleEnabled)
			use := extwire.WebBundleUse{Identity: page.Identity, WebBundleInstance: first.Instance()}
			if err := database.CheckWebBundleUse(t.Context(), use); err != nil {
				t.Fatal(err)
			}
			var noReceipt bool
			if err := database.pool.QueryRow(t.Context(), `SELECT receipt_id IS NULL FROM web_bundle_grants WHERE id=$1`, use.GrantID).Scan(&noReceipt); err != nil || !noReceipt {
				t.Fatalf("grant was not receipt-free: %v", err)
			}
			page.Digest = extwire.PageDigest(strings.Repeat("b", 64))
			page.BackendArtifactDigest = extwire.PageDigest(strings.Repeat("d", 64))
			next := command(extwire.WebBundleQuery, extwire.WebBundleEnabled)
			if next.Grant.ID == use.GrantID || next.ActivationID == use.ActivationID || next.PageRevision == use.PageRevision || !errors.Is(database.CheckWebBundleUse(t.Context(), use), ErrWebBundleStale) {
				t.Fatal("an old lease survived a new backend")
			}
			revoked := command(extwire.WebBundleRevoke, extwire.WebBundlePendingOwner)
			if !revoked.Revoked || revoked.PageRevision == next.PageRevision {
				t.Fatal("revoke did not fence stale clicks")
			}
			command(extwire.WebBundleQuery, extwire.WebBundlePendingOwner)
			if _, err := database.PruneWebBundleInstallation(t.Context(), page.Identity.Manager, extwire.WebBundleInstallation{ExtensionID: page.Identity.ExtensionID, InstallID: page.Identity.InstallID}); err != nil {
				t.Fatal(err)
			}
			database = connectTestDB(t)
			page.SourceRevision = "updated"
			if !command(extwire.WebBundleQuery, extwire.WebBundlePendingOwner).Revoked {
				t.Fatal("lost revocation after reopening")
			}
			command(extwire.WebBundleAuthorize, extwire.WebBundleEnabled)
			page.SourceRevision = "updated-again"
			command(extwire.WebBundleQuery, extwire.WebBundleEnabled)
			if source != extwire.WebBundleUnsigned {
				page.Provenance = extwire.WebBundleUnsigned
				command(extwire.WebBundleQuery, extwire.WebBundlePendingOwner)
				command(extwire.WebBundleAuthorize, extwire.WebBundleEnabled)
			}
			page.ConsentDigest = extwire.PageDigest(strings.Repeat("f", 64))
			command(extwire.WebBundleQuery, extwire.WebBundlePendingOwner)
			command(extwire.WebBundleAuthorize, extwire.WebBundleEnabled)
		})
	}
}

func TestWebBundleConcurrentFirstOpen(t *testing.T) {
	database := open(t)
	owner := webBundleDevice(t, database, "owner-device", true)
	page := webBundleSnapshot(owner.OwnerSubject, "assistant")
	page.Provenance = extwire.WebBundleOfficialSigned
	var group sync.WaitGroup
	instances := make(chan extwire.WebBundleInstance, 8)
	for range cap(instances) {
		group.Go(func() {
			reply, err := webBundleCommand(database, owner, page, extwire.PageSnapshotActivation{}, extwire.WebBundleQuery)
			if err != nil || reply.Status.Grant == nil {
				t.Errorf("first open: %+v %v", reply.Status, err)
				return
			}
			instances <- reply.Status.Instance()
		})
	}
	group.Wait()
	close(instances)
	first := <-instances
	for instance := range instances {
		if instance != first {
			t.Fatalf("concurrent open minted a second instance: %+v and %+v", first, instance)
		}
	}
}
