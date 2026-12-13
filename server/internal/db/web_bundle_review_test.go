package db

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/extwire"
)

func webBundleDevice(t *testing.T, d *DB, name string, enroll bool) devicewire.Caller {
	t.Helper()
	ctx := context.Background()
	const issuer = "fixture-hub"
	owner, err := d.CreateOwnerSubject(ctx, issuer, "Fixture owner", "fixture-admin", "Test enrollment")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.CreateDeviceToken(ctx, DeviceToken{ID: name, Name: "Fixture device", Role: "full", Kind: "ios"}, name+"-hash"); err != nil {
		t.Fatal(err)
	}
	c := devicewire.Caller{Kind: devicewire.CallerKindDevice, CredentialID: devicewire.CredentialID(name), Issuer: issuer,
		OwnerSubject: owner.Subject, BindingRevision: 1, AdmissionID: "fixture-admission"}
	if enroll {
		if _, err := d.EnrollOwner(ctx, issuer, name, owner.Subject, "fixture-admin", "Test enrollment", 0); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func webBundleSnapshot(owner, manager string) extwire.PageSnapshot {
	return extwire.PageSnapshot{
		Identity: extwire.PageSnapshotIdentity{PageSnapshotRef: extwire.PageSnapshotRef{
			Owner: owner, Manager: manager, ExtensionID: "sample-extension", PageID: "sample-page",
		}, InstallID: "install-one"},
		Tier: extwire.WebBundlePrivileged, Digest: extwire.PageDigest(strings.Repeat("a", 64)), Entry: "index.html",
		ConsentDigest: extwire.PageDigest(strings.Repeat("e", 64)), Provenance: extwire.WebBundleUnsigned,
		Files:    []extwire.PageSnapshotFile{{Path: "index.html", SHA256: "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824", Bytes: 5}},
		Contents: map[string][]byte{"index.html": []byte("hello")}, ActionContract: extwire.NewPageActionContract([]string{"preview"}),
		BackendArtifactDigest: extwire.PageDigest(strings.Repeat("c", 64)),
	}
}

func publishWebBundle(t *testing.T, d *DB, c devicewire.Caller, s extwire.PageSnapshot) extwire.PageSnapshotActivation {
	t.Helper()
	out, err := webBundleCommand(d, c, s, extwire.PageSnapshotActivation{}, extwire.WebBundleQuery)
	if err != nil {
		t.Fatal(err)
	}
	a := extwire.PageSnapshotActivation{PageRevision: out.Status.PageRevision}
	err = d.pool.QueryRow(t.Context(), `SELECT activation_id FROM web_bundle_pages WHERE `+webBundlePageKey, webBundlePageArgs(s.Identity.PageSnapshotRef)...).Scan(&a.ActivationID)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func webBundleCommand(d *DB, c devicewire.Caller, s extwire.PageSnapshot, a extwire.PageSnapshotActivation, op extwire.WebBundleOperation) (extwire.WebBundleOwnerReply, error) {
	out, _, err := d.WebBundleOwnerCommand(context.Background(), c, s.Identity.PageSnapshotRef, &s, op, extwire.WebBundleIntent{
		PageRevision: a.PageRevision, Digest: s.Digest,
	}, "fixture-computer")
	return out, err
}

func startReview(t *testing.T, d *DB, c devicewire.Caller, s extwire.PageSnapshot, a extwire.PageSnapshotActivation) extwire.WebBundleReviewBinding {
	t.Helper()
	o, err := webBundleCommand(d, c, s, a, extwire.WebBundleReview)
	if err != nil || o.Run == nil || o.Status.ReviewJobID == "" ||
		o.Status.ReviewExpiresAt.IsZero() || !o.Status.ReviewExpiresAt.Equal(o.Run.Job.ExpiresAt) {
		t.Fatalf("start review: %+v %v", o.Status, err)
	}
	return o.Run.Job.Binding
}

func passingWebBundleReview(b extwire.WebBundleReviewBinding) extwire.WebBundleReviewCompletion {
	return extwire.WebBundleReviewCompletion{Binding: b, Result: extwire.WebBundleReviewResult{
		Verdict: extwire.WebBundlePass, Summary: "Reviewed the sealed files and action contract.", Findings: []string{},
	}}
}

func TestWebBundleSingleOwnerAdmissionRechecked(t *testing.T) {
	d := open(t)
	ctx := t.Context()
	const issuer, device, hash = "personal-hub", "browser-device", "fixture-device-hash"
	if err := d.CreateDeviceToken(ctx, DeviceToken{ID: device, Role: "full", Kind: "web", Name: "Fixture browser"}, hash); err != nil {
		t.Fatal(err)
	}
	caller, err := d.AdmitWebBundleOwner(ctx, issuer, device, hash)
	if err != nil {
		t.Fatal(err)
	}
	master, err := d.AdmitWebBundleOwner(ctx, issuer, "", "")
	if err != nil || caller.OwnerSubject != "hub:"+issuer || master.OwnerSubject != caller.OwnerSubject {
		t.Fatalf("personal subject for both credentials: device %q, master %q, error %v", caller.OwnerSubject, master.OwnerSubject, err)
	}
	s := webBundleSnapshot(caller.OwnerSubject, "assistant")
	a := publishWebBundle(t, d, caller, s)
	if err := d.FinishWebBundleReview(ctx, passingWebBundleReview(startReview(t, d, master, s, a))); err != nil {
		t.Fatal(err)
	}
	o, err := webBundleCommand(d, caller, s, a, extwire.WebBundleAuthorize)
	if err != nil || o.Status.Grant == nil {
		t.Fatalf("authorize: %+v %v", o, err)
	}
	use := extwire.WebBundleUse{Identity: s.Identity, SourceRevision: s.SourceRevision, WebBundleInstance: o.Status.Instance()}
	if err := d.CheckWebBundleUse(ctx, use); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ update, name string }{
		{`UPDATE device_tokens SET kind='link' WHERE id=$1`, "credential kind changed"},
		{`UPDATE device_tokens SET kind='web',expires_at=clock_timestamp() WHERE id=$1`, "credential expired"},
		{`UPDATE device_tokens SET expires_at=NULL,revoked_at=clock_timestamp() WHERE id=$1`, "credential revoked"},
	} {
		if _, err := d.pool.Exec(ctx, tc.update, device); err != nil {
			t.Fatal(err)
		}
		if _, err := webBundleCommand(d, caller, s, a, extwire.WebBundleQuery); !errors.Is(err, ErrOwnerAdmission) {
			t.Fatalf("stale admission after %s: %v", tc.name, err)
		}
	}
	pending := s
	pending.Identity.PageID = "pending-page"
	pendingReview := startReview(t, d, master, pending, publishWebBundle(t, d, master, pending))
	const liveDevice, liveHash = "second-browser", "second-device-hash"
	if err := d.CreateDeviceToken(ctx, DeviceToken{ID: liveDevice, Role: "full", Kind: "web", Name: "Fixture browser"}, liveHash); err != nil {
		t.Fatal(err)
	}
	live, err := d.AdmitWebBundleOwner(ctx, issuer, liveDevice, liveHash)
	if err != nil {
		t.Fatal(err)
	}

	enrollment, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer enrollment.Rollback(ctx)
	if _, err := enrollment.Exec(ctx, `INSERT INTO owner_subjects(issuer,label) VALUES($1,'Fixture owner')`, issuer); err != nil {
		t.Fatal(err)
	}
	// An in-flight first enrollment must serialize with a command holding the prior Hub admission.
	err = pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '100ms'`); err != nil {
			return err
		}
		return lockWebBundleOwner(ctx, tx, master, s.Identity.Owner)
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "55P03" {
		t.Fatalf("the command did not wait on enrollment: %v", err)
	}
	if err := enrollment.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, prior := range []devicewire.Caller{live, master} {
		if _, err := webBundleCommand(d, prior, s, a, extwire.WebBundleRevoke); !errors.Is(err, ErrOwnerAdmission) {
			t.Fatalf("personal admission survived enrollment: %v", err)
		}
	}
	if err := d.CheckWebBundleUse(ctx, use); !errors.Is(err, ErrOwnerAdmission) {
		t.Fatalf("personal lease survived enrollment: %v", err)
	}
	if err := d.FinishWebBundleReview(ctx, passingWebBundleReview(pendingReview)); !errors.Is(err, ErrOwnerAdmission) {
		t.Fatalf("personal review survived enrollment: %v", err)
	}
}

func TestWebBundleReviewGrantIsBoundAndAtomic(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	owner := webBundleDevice(t, d, "owner-device", true)
	unbound := webBundleDevice(t, d, "unbound-device", false)
	unbound.OwnerSubject = owner.OwnerSubject
	other := webBundleDevice(t, d, "other-device", true)
	s := webBundleSnapshot(owner.OwnerSubject, "assistant")
	const legacyContract = `{"allowed_actions":["preview"]}`
	if err := json.Unmarshal([]byte(legacyContract), &s.ActionContract); err != nil {
		t.Fatal(err)
	}
	a := publishWebBundle(t, d, owner, s)
	for _, caller := range []devicewire.Caller{unbound, other} {
		if _, err := webBundleCommand(d, caller, s, a, extwire.WebBundleAuthorize); !errors.Is(err, ErrOwnerAdmission) {
			t.Fatalf("non-owner %s: %v", caller.CredentialID, err)
		}
	}
	b := startReview(t, d, owner, s, a)
	duplicate, err := webBundleCommand(d, owner, s, a, extwire.WebBundleReview)
	if err != nil || duplicate.Run != nil || duplicate.Status.ReviewJobID != b.JobID || duplicate.Status.ReviewExpiresAt.IsZero() {
		t.Fatalf("duplicate review: %+v %v", duplicate, err)
	}
	for _, mutate := range []func(*extwire.WebBundleReviewBinding){
		func(b *extwire.WebBundleReviewBinding) { b.JobID = "anything" },
		func(b *extwire.WebBundleReviewBinding) { b.Digest = extwire.PageDigest(strings.Repeat("b", 64)) },
		func(b *extwire.WebBundleReviewBinding) { b.MachineID = "other-computer" },
		func(b *extwire.WebBundleReviewBinding) { b.SessionID = "chat-session" },
		func(b *extwire.WebBundleReviewBinding) { b.RunID = "other-run" },
	} {
		forged := passingWebBundleReview(b)
		mutate(&forged.Binding)
		if err := d.FinishWebBundleReview(ctx, forged); !errors.Is(err, ErrWebBundleStale) {
			t.Fatalf("unbound completion %+v: %v", forged.Binding, err)
		}
	}
	if current, err := webBundleCommand(d, owner, s, a, extwire.WebBundleQuery); err != nil || current.Status.Receipt != nil || current.Status.Grant != nil {
		t.Fatalf("unbound completion changed authority: %+v %v", current.Status, err)
	}
	if err := d.FinishWebBundleReview(ctx, passingWebBundleReview(b)); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishWebBundleReview(ctx, passingWebBundleReview(b)); !errors.Is(err, ErrWebBundleStale) {
		t.Fatalf("duplicate completion: %v", err)
	}
	status, err := webBundleCommand(d, owner, s, a, extwire.WebBundleQuery)
	if err != nil || status.Status.State != extwire.WebBundlePendingOwner || status.Status.Receipt == nil ||
		status.Status.Grant != nil || !status.Status.ReviewExpiresAt.IsZero() {
		t.Fatalf("PASS without owner authorization: %+v %v", status.Status, err)
	}
	if _, err := d.pool.Exec(ctx, `UPDATE web_bundle_reviews SET verdict='HIGH_RISK' WHERE receipt_id=$1`, status.Status.Receipt.ID); err == nil {
		t.Fatal("receipt was editable")
	}
	if _, err := d.pool.Exec(ctx, `DELETE FROM web_bundle_reviews WHERE receipt_id=$1`, status.Status.Receipt.ID); err == nil {
		t.Fatal("receipt was deletable")
	}
	var digest, tier, backend string
	var sameContract bool
	err = d.pool.QueryRow(ctx, `SELECT digest_d,tier,action_contract=$2::jsonb,backend_artifact_digest FROM web_bundle_reviews WHERE receipt_id=$1`,
		status.Status.Receipt.ID, legacyContract).Scan(&digest, &tier, &sameContract, &backend)
	if err != nil || digest != string(s.Digest) || tier != string(s.Tier) || backend != string(s.BackendArtifactDigest) || !sameContract {
		t.Fatalf("receipt metadata: %s %s same contract=%t %s %v", digest, tier, sameContract, backend, err)
	}
	var wg sync.WaitGroup
	results := make(chan extwire.WebBundleGrantID, 6)
	for range cap(results) {
		wg.Go(func() {
			g, err := webBundleCommand(d, owner, s, a, extwire.WebBundleAuthorize)
			if err != nil || g.Status.State != extwire.WebBundleEnabled || g.Status.Grant == nil || g.Status.Grant.ReceiptID != "" {
				t.Errorf("authorize concurrently: %+v %v", g.Status, err)
				return
			}
			results <- g.Status.Grant.ID
		})
	}
	wg.Wait()
	close(results)
	var grant extwire.WebBundleGrantID
	for id := range results {
		if grant != "" && grant != id {
			t.Fatalf("duplicate authorization created %s and %s", grant, id)
		}
		grant = id
	}
	use := extwire.WebBundleUse{Identity: s.Identity, WebBundleInstance: extwire.WebBundleInstance{
		WebBundleIntent: status.Status.WebBundleIntent, ActivationID: status.Status.ActivationID,
		GrantID: grant, BackendArtifactDigest: status.Status.BackendArtifactDigest,
	}}
	if err := d.CheckWebBundleUse(ctx, use); err != nil {
		t.Fatal(err)
	}
	revoked, err := webBundleCommand(d, owner, s, a, extwire.WebBundleRevoke)
	if err != nil || revoked.Status.State != extwire.WebBundlePendingOwner || revoked.Status.PageRevision == a.PageRevision {
		t.Fatalf("revoked state: %+v %v", revoked.Status, err)
	}
	if err := d.CheckWebBundleUse(ctx, use); !errors.Is(err, ErrWebBundleStale) {
		t.Fatalf("old instance/confirmation after revoke: %v", err)
	}
	if _, err := webBundleCommand(d, owner, s, a, extwire.WebBundleAuthorize); !errors.Is(err, ErrWebBundleStale) {
		t.Fatalf("delayed click after revoke: %v", err)
	}
	a.PageRevision = revoked.Status.PageRevision
	newGrant, err := webBundleCommand(d, owner, s, a, extwire.WebBundleAuthorize)
	if err != nil || newGrant.Status.Grant == nil || newGrant.Status.Grant.ID == grant {
		t.Fatalf("fresh authorization: %+v %v", newGrant.Status, err)
	}
	use.PageRevision = a.PageRevision
	if err := d.CheckWebBundleUse(ctx, use); !errors.Is(err, ErrWebBundleStale) {
		t.Fatalf("old confirmation with refreshed revision: %v", err)
	}
}

func TestWebBundleReviewDoesNotDecideAuthorization(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	owner := webBundleDevice(t, d, "owner-device", true)
	for _, c := range []struct {
		name    string
		verdict extwire.WebBundleVerdict
		failure extwire.WebBundleReviewFailure
	}{
		{"high-risk", extwire.WebBundleHighRisk, ""},
		{"incomplete", extwire.WebBundleIncomplete, ""},
		{"missing", extwire.WebBundleIncomplete, extwire.ReviewMissing},
		{"truncated", extwire.WebBundleIncomplete, extwire.ReviewTruncated},
		{"timeout", extwire.WebBundleIncomplete, extwire.ReviewTimeout},
		{"unisolated", extwire.WebBundleIncomplete, extwire.ReviewIsolation},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := webBundleSnapshot(owner.OwnerSubject, "assistant")
			s.Identity.PageID = extwire.WebBundlePageID(c.name)
			if c.failure == extwire.ReviewMissing {
				delete(s.Contents, s.Entry)
			}
			a := publishWebBundle(t, d, owner, s)
			b := startReview(t, d, owner, s, a)
			done := passingWebBundleReview(b)
			switch c.failure {
			case extwire.ReviewTimeout:
				if _, err := d.pool.Exec(ctx, `UPDATE web_bundle_pages SET review_job=jsonb_set(review_job,'{expires_at}',to_jsonb(clock_timestamp()-interval '1 second')) WHERE activation_id=$1`, a.ActivationID); err != nil {
					t.Fatal(err)
				}
			case extwire.ReviewTruncated:
				done.Result.Findings = nil
			case extwire.ReviewIsolation:
				done.Result = extwire.IncompleteWebBundleReview(extwire.ReviewIsolation)
			case "":
				done.Result.Verdict = c.verdict
			}
			if err := d.FinishWebBundleReview(ctx, done); err != nil {
				t.Fatal(err)
			}
			o, err := webBundleCommand(d, owner, s, a, extwire.WebBundleQuery)
			if err != nil || o.Status.State != extwire.WebBundlePendingOwner || o.Status.Receipt == nil ||
				o.Status.Receipt.Verdict != c.verdict || o.Status.Receipt.Failure != c.failure {
				t.Fatalf("review receipt: %+v %v", o.Status, err)
			}
			if enabled, err := webBundleCommand(d, owner, s, a, extwire.WebBundleAuthorize); err != nil || enabled.Status.Grant == nil || enabled.Status.Grant.ReceiptID != "" {
				t.Fatalf("could not authorize independently of %s: %v", c.name, err)
			}
		})
	}
}

func TestWebBundleActivationFencesReviewRollbackAndReinstall(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	owner := webBundleDevice(t, d, "owner-device", true)
	s := webBundleSnapshot(owner.OwnerSubject, "assistant")
	a := publishWebBundle(t, d, owner, s)
	if err := d.FinishWebBundleReview(ctx, passingWebBundleReview(startReview(t, d, owner, s, a))); err != nil {
		t.Fatal(err)
	}
	o, err := webBundleCommand(d, owner, s, a, extwire.WebBundleAuthorize)
	if err != nil || o.Status.Grant == nil {
		t.Fatalf("initial grant: %+v %v", o, err)
	}
	use := extwire.WebBundleUse{Identity: s.Identity, WebBundleInstance: o.Status.Instance()}
	other := s
	other.Identity.Manager = "other-manager"
	otherActivation := publishWebBundle(t, d, owner, other)
	if got, err := webBundleCommand(d, owner, other, otherActivation, extwire.WebBundleQuery); err != nil || got.Status.Grant != nil {
		t.Fatalf("cross-manager grant: %v", err)
	}
	upgrade := s
	upgrade.Digest = extwire.PageDigest(strings.Repeat("b", 64))
	upgrade.BackendArtifactDigest = extwire.PageDigest(strings.Repeat("d", 64))
	up := publishWebBundle(t, d, owner, upgrade)
	if err := d.CheckWebBundleUse(ctx, use); !errors.Is(err, ErrWebBundleStale) {
		t.Fatalf("upgrade left an old instance open: %v", err)
	}
	b := startReview(t, d, owner, upgrade, up)
	started, complete := make(chan struct{}), make(chan struct{})
	reviewErr := make(chan error, 1)
	go func() {
		close(started)
		<-complete
		reviewErr <- d.FinishWebBundleReview(ctx, passingWebBundleReview(b))
	}()
	<-started
	rollback := publishWebBundle(t, d, owner, s)
	close(complete)
	if err := <-reviewErr; !errors.Is(err, ErrWebBundleStale) {
		t.Fatalf("upgrade/rollback let the outstanding review finish: %v", err)
	}
	if got, err := webBundleCommand(d, owner, s, rollback, extwire.WebBundleQuery); err != nil || got.Status.Grant == nil || got.Status.Grant.ID == use.GrantID {
		t.Fatalf("rollback did not rotate the grant: %+v %v", got.Status, err)
	}
	if _, err := d.PruneWebBundleInstallation(ctx, s.Identity.Manager, extwire.WebBundleInstallation{ExtensionID: s.Identity.ExtensionID}); err != nil {
		t.Fatal(err)
	}
	s.Identity.InstallID = "install-two"
	reinstall := publishWebBundle(t, d, owner, s)
	if got, err := webBundleCommand(d, owner, s, reinstall, extwire.WebBundleQuery); err != nil || got.Status.Grant != nil {
		t.Fatalf("reinstall resurrected a prior grant: %v", err)
	}
	if err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		_, err := retireWebBundlePage(ctx, tx, s.Identity.PageSnapshotRef, rollback.ActivationID)
		return err
	}); !errors.Is(err, ErrWebBundleStale) {
		t.Fatalf("late uninstall affected replacement: %v", err)
	}
	var history int
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM web_bundle_grants WHERE id=$1 AND revoked_at IS NOT NULL`, use.GrantID).Scan(&history); err != nil || history != 1 {
		t.Fatalf("historical grant lost: count %d, error %v", history, err)
	}
}
