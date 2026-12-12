//go:build integration

package database

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/adapter"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/ratings"
)

// The API role sees its own candidate and audit insert before the outbox write.
// Return the generated revision ID so a fresh read can check that exact proof.
func rejectVersionAdoptionOutbox(t *testing.T, ctx context.Context, db *housekeepingDatabase, resourceID, label string) func() {
	t.Helper()
	remove := func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, err := db.operator.Exec(cleanupCtx, `
DROP TRIGGER IF EXISTS reject_adoption_outbox ON outbox_events;
DROP FUNCTION IF EXISTS reject_adoption_outbox()`); err != nil {
			t.Errorf("remove adoption outbox rejection: %v", err)
		}
	}
	t.Cleanup(remove)
	if _, err := db.operator.Exec(ctx, fmt.Sprintf(`
CREATE FUNCTION reject_adoption_outbox() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE candidate uuid;
BEGIN
  SELECT r.id INTO candidate
    FROM resource_versions v
    JOIN resource_version_revisions r ON r.tenant_id=v.tenant_id AND r.resource_version_id=v.id AND r.id=v.candidate_revision_id
    JOIN audit_events a ON a.tenant_id=v.tenant_id AND a.target_id=NEW.subject
   WHERE v.tenant_id=NEW.tenant_id AND v.id::text=NEW.subject AND v.resource_id='%s' AND v.version='%s'
     AND v.revision=1 AND r.revision_number=1 AND r.adoption_provenance IS NOT NULL
     AND a.action='resource_version.created' AND a.target_type='resource_version'
     AND a.details->'facts'->>'revisionId'=r.id::text AND a.after_digest=NEW.data->>'digest';
  IF FOUND THEN
    RAISE EXCEPTION 'injected adoption outbox failure' USING DETAIL=candidate::text;
  END IF;
  RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION reject_adoption_outbox() FROM PUBLIC;
CREATE TRIGGER reject_adoption_outbox BEFORE INSERT ON outbox_events FOR EACH ROW
WHEN (NEW.tenant_id='%s' AND NEW.event_type='%s')
EXECUTE FUNCTION reject_adoption_outbox()`, resourceID, label, housekeepingTenantA, catalog.CanonicalEventType("resource_version.created"))); err != nil {
		t.Fatal(err)
	}
	return remove
}

// Exclude only the expected new rows on retry. This fixture uses inline cards,
// so any shared document blobs must remain identical throughout.
func readAdoptionRows(t *testing.T, ctx context.Context, db *housekeepingDatabase, added *catalog.ExternalVersionAdoption) string {
	t.Helper()
	var version, revision, representation, evidence, audit, outbox string
	if added != nil {
		version, revision, evidence = added.Version.ID, added.VersionRevision.ID, added.Evidence.ID
		if len(added.VersionRevision.Representations) != 1 {
			t.Fatal("expected one adopted Agent Card")
		}
		representation = added.VersionRevision.Representations[0].ID
		if err := db.operator.QueryRow(ctx, `
SELECT a.id,o.id FROM audit_events a
JOIN outbox_events o ON o.tenant_id=a.tenant_id AND o.subject=a.target_id AND o.created_at=a.occurred_at
WHERE a.tenant_id=$1 AND a.target_id=$2 AND a.target_type='resource_version' AND a.action='resource_version.created'
  AND a.details->'facts'->>'revisionId'=$3 AND o.event_type=$4 AND NOT o.is_internal AND o.data->>'digest'=a.after_digest`,
			housekeepingTenantA, version, revision, catalog.CanonicalEventType("resource_version.created")).Scan(&audit, &outbox); err != nil {
			t.Fatal("read retried adoption evidence pair", err)
		}
	}
	var state string
	if err := db.operator.QueryRow(ctx, `
SELECT jsonb_build_object(
  'versions', (SELECT jsonb_agg(v ORDER BY v.id) FROM resource_versions v WHERE tenant_id=$1 AND id::text<>$2),
  'revisions', (SELECT jsonb_agg(r ORDER BY r.id) FROM resource_version_revisions r WHERE tenant_id=$1 AND id::text<>$3),
  'cards', (SELECT jsonb_agg(c ORDER BY c.id) FROM representations c WHERE tenant_id=$1 AND id::text<>$4),
  'blobs', (SELECT jsonb_agg(d ORDER BY d.id) FROM document_blobs d WHERE tenant_id=$1),
  'evidence', (SELECT jsonb_agg(e ORDER BY e.id) FROM evidence_sets e WHERE tenant_id=$1 AND id::text<>$5),
  'runs', (SELECT jsonb_agg(r ORDER BY r.evidence_set_id) FROM version_validation_runs r WHERE tenant_id=$1 AND evidence_set_id::text<>$5),
  'audit', (SELECT jsonb_agg(a ORDER BY a.id) FROM audit_events a WHERE tenant_id=$1 AND id::text<>$6),
  'outbox', (SELECT jsonb_agg(o ORDER BY o.id) FROM outbox_events o WHERE tenant_id=$1 AND id::text<>$7)
)::text`, housekeepingTenantA, version, revision, representation, evidence, audit, outbox).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// Real ingestion and least-privilege runtime logins qualify the append, not
// owner-written provenance. Each invocation owns its schema and roles.
func TestPostgresVersionAdoption(t *testing.T) {
	db := newHousekeepingDatabase(t)
	repo, err := NewPostgresRepository(db.api)
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte(t.Name()))
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Microsecond))
	service, err := catalog.NewService(catalog.Options{Repository: repo, Clock: clk, IDs: id.Generator{}, Validator: adapter.NewRegistry(), CursorKey: key[:], Policy: "adoption-integration"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantA, Subject: "version-adopter", Roles: []identity.Role{identity.RoleTenantAdmin}})
	ns, err := service.CreateNamespace(ctx, catalog.CreateNamespaceInput{Slug: "adoption", DisplayName: "Adoption"})
	if err != nil {
		t.Fatal(err)
	}
	pub, err := service.CreatePublisher(ctx, catalog.CreatePublisherInput{DisplayName: "Local", Domains: []string{"remote.example"}})
	if err != nil {
		t.Fatal(err)
	}
	outbound := &postgresFederationFetcher{policyDigest: "sha256:" + strings.Repeat("a", 64), result: fetcher.Result{Status: 200, MediaType: "application/ard+json", FetchedAt: clk.Now()}}
	set := func(label string) {
		outbound.result.Body = []byte(fmt.Sprintf(`{"entries":[{"identifier":"urn:air:remote.example:agents:adopt","version":%q,"displayName":"Upstream","description":"Upstream metadata","type":"application/a2a-agent-card+json","data":{"name":"Upstream","version":%q}}]}`, label, label))
		outbound.result.FetchedAt = clk.Now()
	}
	set("opaque-first")
	manager, err := federation.NewManager(db.federation, outbound, clk, id.Generator{}, federation.WithObservationAdopter(service), federation.WithVersionAdoption(true))
	if err != nil {
		t.Fatal(err)
	}
	inspection, err := manager.Inspect(ctx, "https://remote.example/ard.json")
	if err != nil {
		t.Fatal(err)
	}
	source, err := manager.Connect(ctx, federation.ConnectInput{InspectionID: inspection.ID, DisplayName: "Upstream", Scope: federation.Scope{Kinds: []catalog.Kind{catalog.KindAgent}}, RetrievalMode: federation.RetrievalIndexed, Reason: "Owned version fixture"})
	if err != nil {
		t.Fatal(err)
	}
	workerRepo, err := NewPostgresRepository(db.worker)
	if err != nil {
		t.Fatal(err)
	}
	workerStore, err := NewPostgresFederationStore(workerRepo)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := federation.NewManager(workerStore, outbound, clk, id.Generator{})
	if err != nil {
		t.Fatal(err)
	}
	selectVersion := func(label string) (federation.Observation, federation.ObservationOccurrence) {
		t.Helper()
		clk.Advance(time.Second)
		set(label)
		snapshot, err := syncClaimedFixture(t, db, ctx, worker, source.ID)
		if err != nil || snapshot.State != federation.SnapshotComplete {
			t.Fatal("sync", err)
		}
		items, _, err := db.federation.ListCurrentObservations(ctx, housekeepingTenantA, source.ID, 10)
		if err != nil || len(items) != 1 {
			t.Fatal("current", len(items), err)
		}
		occurrences, _, err := db.federation.ListObservationOccurrences(ctx, housekeepingTenantA, items[0].ID, 10)
		if err != nil || len(occurrences) != 1 {
			t.Fatal("occurrences", err)
		}
		return items[0], occurrences[0]
	}
	old, occ := selectVersion("opaque-first")
	first, err := manager.AdoptObservation(ctx, old.ID, federation.AdoptInput{SnapshotID: occ.SnapshotID, RetrievalDigest: occ.RetrievalDigest, EntryLocation: occ.EntryLocation, NamespaceID: ns.ID, PublisherID: pub.ID, DisplayName: "My local title", Description: "Keep my custom description", Visibility: catalog.VisibilityPrivate})
	if err != nil {
		t.Fatal(err)
	}
	origin, err := repo.GetOriginatingPrincipal(ctx, housekeepingTenantA, "resource", first.Resource.ID)
	if err != nil {
		t.Fatal(err)
	}
	var last federation.Observation
	var lastOccurrence federation.ObservationOccurrence
	var lastAdoptedRevisionID string
	readChanges := func(check string) []federation.UpstreamChange {
		t.Helper()
		rows, err := manager.UpstreamChanges(ctx, federation.UpstreamChangesQuery{Check: check, NamespaceID: ns.ID, SourceID: source.ID, Limit: 20})
		if err != nil {
			t.Fatal("upstream inventory", err)
		}
		return rows
	}
	if rows := readChanges("all"); len(rows) != 0 {
		t.Fatal("equal adopted evidence", rows)
	}
	// More than one hundred real adopted Versions exercise store-bound projection.
	for n := 0; n < 101; n++ {
		label := fmt.Sprintf("opaque-%03d", n)
		obs, occ := selectVersion(label)
		last = obs
		lastOccurrence = occ
		input := federation.AdoptVersionInput{ObservationID: obs.ID, SnapshotID: occ.SnapshotID, RetrievalDigest: occ.RetrievalDigest, EntryLocation: occ.EntryLocation, PriorVersionRevisionID: first.VersionRevision.ID}
		var beforeAppend string
		if n == 0 || n == 100 {
			rows := readChanges("all")
			if len(rows) != 1 || rows[0].Outcome != "unadopted_version" || rows[0].Target.ResourceID != first.Resource.ID || rows[0].Target.PriorVersionRevisionID != first.VersionRevision.ID || rows[0].Occurrence != occ || rows[0].LatestAttempt == nil || rows[0].LatestAttempt.SnapshotID != occ.SnapshotID {
				t.Fatal("upstream selection", rows)
			}
			if rows := readChanges("entry_comparison"); len(rows) != 0 {
				t.Fatal("wrong check", rows)
			}
			if n == 100 {
				beforeAppend = readAdoptionRows(t, ctx, db, nil)
				remove := rejectVersionAdoptionOutbox(t, ctx, db, first.Resource.ID, label)
				failed, err := manager.AdoptVersion(ctx, first.Resource.ID, input)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "injected adoption outbox failure" {
					t.Fatal("expected scoped adoption outbox rejection", err)
				}
				if !reflect.DeepEqual(failed, catalog.ExternalVersionAdoption{}) || readAdoptionRows(t, ctx, db, nil) != beforeAppend {
					t.Fatal("rejected adoption returned or retained a partial append")
				}
				if _, _, err := repo.GetVersionAdoptionProof(ctx, housekeepingTenantA, first.Resource.ID, pgErr.Detail); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
					t.Fatal("rejected adoption proof remained visible", err)
				}
				if !reflect.DeepEqual(readChanges("all"), rows) {
					t.Fatal("rejected adoption changed the unadopted occurrence")
				}
				remove()
			}
		}
		if n == 0 {
			var wg sync.WaitGroup
			results := make(chan error, 2)
			for range 2 {
				wg.Go(func() { _, err := manager.AdoptVersion(ctx, first.Resource.ID, input); results <- err })
			}
			wg.Wait()
			close(results)
			successes, conflicts := 0, 0
			for err := range results {
				switch {
				case err == nil:
					successes++
				case catalog.ErrorCodeOf(err) == catalog.CodeConflict:
					conflicts++
				default:
					t.Fatal("competing append", err)
				}
			}
			if successes != 1 || conflicts != 1 {
				t.Fatal("competing append", successes, conflicts)
			}
		} else {
			appended, err := manager.AdoptVersion(ctx, first.Resource.ID, input)
			if err != nil {
				t.Fatal("append", n, err)
			}
			if n == 100 {
				want := catalog.AdoptionProvenance{
					ObservationID: obs.ID, SourceID: source.ID, SourceRevision: occ.SourceRevision, SnapshotID: occ.SnapshotID,
					RetrievalDigest: occ.RetrievalDigest, EntryLocation: occ.EntryLocation, ExactEntryDigest: occ.ExactEntryDigest,
					NormalizedEntryDigest: occ.NormalizedEntryDigest, NormalizationProfile: obs.NormalizationProfile,
					AdoptedBy: "version-adopter", AdoptedAt: clk.Now(),
				}
				version, err := repo.GetVersionByLabel(ctx, housekeepingTenantA, first.Resource.ID, label)
				if err != nil || version.ID != appended.Version.ID || version.Revision != 1 || version.CandidateRevisionID != appended.VersionRevision.ID {
					t.Fatal("retried adoption candidate", err)
				}
				revision, evidence, err := repo.GetVersionRevision(ctx, housekeepingTenantA, version.CandidateRevisionID)
				if err != nil || revision.ResourceVersionID != version.ID || revision.RevisionNumber != 1 || revision.Adoption == nil || *revision.Adoption != want ||
					revision.EvidenceSetID != appended.Evidence.ID || evidence.ID != appended.Evidence.ID || len(revision.Representations) != 1 {
					t.Fatal("retried adoption provenance or validation evidence", err)
				}
				if readAdoptionRows(t, ctx, db, &appended) != beforeAppend {
					t.Fatal("retry changed other rows or retained extra adoption evidence")
				}
			}
			lastAdoptedRevisionID = appended.VersionRevision.ID
		}
	}
	if rows := readChanges("all"); len(rows) != 0 {
		t.Fatal("existing Version in a large history", rows)
	}
	retained, _, err := repo.GetVersionRevision(ctx, housekeepingTenantA, first.VersionRevision.ID)
	if err != nil || !reflect.DeepEqual(retained.Adoption, first.VersionRevision.Adoption) || retained.ContentSetDigest != first.VersionRevision.ContentSetDigest {
		t.Fatal("rewrote old proof", err)
	}
	resource, err := repo.GetResource(ctx, housekeepingTenantA, first.Resource.ID)
	if err != nil || !reflect.DeepEqual(resource, first.Resource) {
		t.Fatal("rewrote parent", err)
	}
	listing, err := repo.GetListing(ctx, housekeepingTenantA, first.Listing.ID)
	if err != nil || listing.CandidateRevisionID != first.ListingRevision.ID || listing.CurrentReleaseID != "" {
		t.Fatal("changed Listing", err)
	}
	after, err := repo.GetOriginatingPrincipal(ctx, housekeepingTenantA, "resource", first.Resource.ID)
	if err != nil || after != origin {
		t.Fatal("changed creator", err)
	}
	target, err := manager.VersionAdoptionTarget(ctx, old.ID)
	if err != nil || target.Version == old.Version || target.ResourceID != first.Resource.ID {
		t.Fatal("exact bounded destination", target, err)
	}
	signalCtx, _, err := identity.WithCollectionContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	signalTarget := ratings.Target{Origin: "foreign", SourceID: source.ID, PresentationGeneration: federation.EffectivePresentationGeneration(source), Identifier: last.Identifier, Kind: last.Kind, VersionPresent: true, Version: last.Version}
	signals, err := db.federation.RatingSignals(signalCtx, housekeepingTenantA, []federation.RatingSignalTarget{{Target: signalTarget, EntryDigest: last.NormalizedEntryDigest}})
	if err != nil || signals[ratings.Key(signalTarget)].ImportedResourceID != first.Resource.ID || signals[ratings.Key(signalTarget)].ChangedEntry {
		t.Fatal("exact selected signal", signals, err)
	}
	signals, err = db.federation.RatingSignals(signalCtx, housekeepingTenantA, []federation.RatingSignalTarget{{Target: signalTarget, EntryDigest: "sha256:" + strings.Repeat("b", 64)}})
	if err != nil || !signals[ratings.Key(signalTarget)].ChangedEntry {
		t.Fatal("changed entry hidden", signals, err)
	}
	signalTarget.Version = "unadopted"
	signals, err = db.federation.RatingSignals(signalCtx, housekeepingTenantA, []federation.RatingSignalTarget{{Target: signalTarget}})
	if err != nil || signals[ratings.Key(signalTarget)].ImportedResourceID != "" {
		t.Fatal("false import", err)
	}
	other := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantB, Subject: "other-adopter", Roles: []identity.Role{identity.RoleTenantAdmin}})
	if _, _, err := repo.GetVersionAdoptionProof(other, housekeepingTenantB, first.Resource.ID, first.VersionRevision.ID); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
		t.Fatal("cross-tenant proof", err)
	}
	if _, err := manager.VersionAdoptionTarget(other, last.ID); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
		t.Fatal("cross-tenant target lookup", err)
	}
	if _, err := manager.AdoptVersion(other, first.Resource.ID, federation.AdoptVersionInput{ObservationID: last.ID, SnapshotID: lastOccurrence.SnapshotID, RetrievalDigest: lastOccurrence.RetrievalDigest, EntryLocation: lastOccurrence.EntryLocation, PriorVersionRevisionID: first.VersionRevision.ID}); catalog.ErrorCodeOf(err) != catalog.CodeNotFound {
		t.Fatal("cross-tenant append", err)
	}
	var versions, audits int
	if err := db.operator.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM resource_versions WHERE tenant_id=$1 AND resource_id=$2),(SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND action='resource_version.created')`, housekeepingTenantA, first.Resource.ID).Scan(&versions, &audits); err != nil || versions != 102 || audits != 101 {
		t.Fatal("atomic count", versions, audits, err)
	}
	if err := db.operator.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM resource_versions WHERE tenant_id=$1),(SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND action='resource_version.created')`, housekeepingTenantB).Scan(&versions, &audits); err != nil || versions != 0 || audits != 0 {
		t.Fatal("cross-tenant append changed caller state", versions, audits, err)
	}
	// Repeat one adopted label with new metadata, alongside two additional opaque labels.
	clk.Advance(time.Second)
	set(last.Version)
	entry := strings.TrimSuffix(strings.TrimPrefix(string(outbound.result.Body), `{"entries":[`), `]}`)
	changedEntry := strings.Replace(entry, "Upstream metadata", "Changed metadata", 1)
	nextEntry := strings.ReplaceAll(entry, last.Version, "next-candidate")
	otherEntry := strings.ReplaceAll(entry, last.Version, "previous-looking")
	outbound.result.Body = []byte(`{"entries":[` + changedEntry + "," + nextEntry + "," + nextEntry + "," + otherEntry + `]}`)
	snap, err := syncClaimedFixture(t, db, ctx, worker, source.ID)
	if err != nil || snap.State != federation.SnapshotComplete {
		t.Fatal("refresh", snap.State, err)
	}
	changes := readChanges("entry_comparison")
	if len(changes) != 1 || changes[0].Outcome != "changed_entry" || changes[0].Target.UpstreamVersion != last.Version || changes[0].Target.PriorVersionRevisionID != lastAdoptedRevisionID || changes[0].PriorDigest != last.NormalizedEntryDigest || changes[0].Occurrence.NormalizedEntryDigest == changes[0].PriorDigest {
		t.Fatal("changed metadata", changes)
	}
	if rows := readChanges("unadopted_version"); len(rows) != 2 {
		t.Fatal("distinct new observations", rows)
	} else {
		for _, row := range rows {
			if row.Target.UpstreamVersion == "next-candidate" && row.Occurrence.EntryLocation != "/entries/1" {
				t.Fatal("repeated entry selection", row)
			}
		}
	}
	q := federation.UpstreamChangesQuery{Check: "all", Limit: 1}
	page, err := manager.UpstreamChanges(ctx, q)
	if err != nil || len(page) != 2 {
		t.Fatal("lookahead", page, err)
	}
	q.AfterID = page[0].Occurrence.ObservationID
	nextPage, err := manager.UpstreamChanges(ctx, q)
	if err != nil || len(nextPage) != 2 || nextPage[0].Occurrence.ObservationID != page[1].Occurrence.ObservationID {
		t.Fatal("keyset", nextPage, err)
	}
	if rows, err := manager.UpstreamChanges(other, q); err != nil || len(rows) != 0 {
		t.Fatal("foreign inventory", rows, err)
	}
	evidenceOnly := postgresFixtureContext(t, db, t.Context(), identity.Actor{TenantID: housekeepingTenantA, Subject: "source-observer", Roles: []identity.Role{identity.RoleSourceAdmin}})
	if rows, err := manager.UpstreamChanges(evidenceOnly, q); err != nil || len(rows) != 0 {
		t.Fatal("source evidence alone disclosed editable Resources", rows, err)
	}
	store, err := NewPostgresIdentityStore(repo)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := identity.NewService(identity.ServiceOptions{Store: store, Clock: clk, IDs: id.Generator{}, CursorKey: key[:]})
	if err != nil {
		t.Fatal(err)
	}
	grant, err := authority.GrantRole(ctx, identity.GrantRoleInput{Subject: "source-observer", ActorType: identity.ActorHuman, Role: identity.RoleContributor, NamespaceID: ns.ID, Reason: "Maintain adopted Resources"}, "upstream-edit")
	if err != nil {
		t.Fatal(err)
	}
	// The new maintainer can inspect another user's adoption. Paging and exact
	// rechecks must leave the job queue, audit, outbox and governed state alone.
	counts := func() [5]int {
		t.Helper()
		var n [5]int
		if err := db.operator.QueryRow(ctx, `SELECT
		  (SELECT count(*) FROM jobs WHERE tenant_id=$1),
		  (SELECT count(*) FROM audit_events WHERE tenant_id=$1),
		  (SELECT count(*) FROM outbox_events WHERE tenant_id=$1),
		  (SELECT count(*) FROM resource_versions WHERE tenant_id=$1),
		  (SELECT count(*) FROM listing_releases WHERE tenant_id=$1)`, housekeepingTenantA).Scan(&n[0], &n[1], &n[2], &n[3], &n[4]); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := counts()
	outbound.beforeReturn = func() error { t.Fatal("inventory contacted the Source"); return nil }
	exact := federation.UpstreamChangesQuery{Check: "entry_comparison", ObservationID: changes[0].Occurrence.ObservationID, Limit: 1}
	if rows, err := manager.UpstreamChanges(evidenceOnly, exact); err != nil || !reflect.DeepEqual(rows, changes) {
		t.Fatal("scoped adoption evidence", rows, err)
	}
	if rows, err := manager.UpstreamChanges(evidenceOnly, q); err != nil || !reflect.DeepEqual(rows, nextPage) {
		t.Fatal("scoped continuation", rows, err)
	}
	if after := counts(); after != before {
		t.Fatalf("inventory reads changed retained state: %v to %v", before, after)
	}
	if _, err := authority.RevokeRole(ctx, grant.ID, "End adoption maintenance", "upstream-revoke", grant.Revision); err != nil {
		t.Fatal(err)
	}
	if rows, err := manager.UpstreamChanges(evidenceOnly, exact); err != nil || len(rows) != 0 {
		t.Fatal("revoked namespace grant disclosed the selected observation", rows, err)
	}
	// The maintained inventory must still use the complete snapshot after the
	// real worker records a failed refresh. Only the latest-attempt fact advances.
	clk.Advance(time.Hour)
	outbound.beforeReturn = nil
	outbound.result.Status = 503
	outbound.result.FetchedAt = clk.Now()
	failed, syncErr := syncClaimedFixture(t, db, ctx, worker, source.ID)
	if syncErr == nil || failed.State != federation.SnapshotFailed || failed.CompletedAt == nil || !failed.CompletedAt.After(changes[0].SnapshotCompletedAt) {
		t.Fatal("expected a later failed refresh", failed.State, syncErr)
	}
	rows := readChanges("entry_comparison")
	if len(rows) != 1 {
		t.Fatal("failed refresh lost the changed entry", rows)
	}
	attempt := rows[0].LatestAttempt
	if attempt == nil || attempt.SnapshotID != failed.ID || attempt.Revision != source.Revision ||
		attempt.State != federation.SnapshotFailed || !attempt.CompletedAt.Equal(*failed.CompletedAt) {
		t.Fatal("inventory did not report the failed attempt", attempt)
	}
	if rows[0].Occurrence != changes[0].Occurrence || !rows[0].SnapshotCompletedAt.Equal(changes[0].SnapshotCompletedAt) ||
		rows[0].Target != changes[0].Target || rows[0].PriorDigest != changes[0].PriorDigest || rows[0].Outcome != "changed_entry" {
		t.Fatal("failed refresh replaced complete adoption evidence", rows[0])
	}
	if _, err := manager.SetStatus(ctx, source.ID, federation.SourcePaused, source.Revision, federation.StatusChangeInput{Reason: "Pause after inventory selection"}); err != nil {
		t.Fatal(err)
	}
	if rows := readChanges("all"); len(rows) != 0 {
		t.Fatal("paused Source suggested changes", rows)
	}
	// Native validation errors remain evidence on drafts; they are not waived.
	if first.VersionRevision.EvidenceSetID == "" || len(first.VersionRevision.Representations) == 0 {
		t.Fatal("missing native evidence")
	}
}
