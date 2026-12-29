//go:build integration

package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/publication"
)

func TestPostgresMCPRegistryPublicationLedger(t *testing.T) {
	db := newHousekeepingDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	created := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var schema string
	if err := db.operator.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	tx, err := db.operator.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	if err = verifyRestoreConstraints(ctx, tx, schema); err != nil {
		t.Error(err)
	}
	if err = verifyRestoreTriggers(ctx, tx, schema); err != nil {
		t.Error(err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	const host = "mcp.example.test"
	const name = "test.example/docs"
	const version = "2.4.0+build.7"

	candidate := func(tenant string, number, generation int, description string) publication.RegistrySnapshot {
		definition := []byte(fmt.Sprintf(`{"name":%q,"version":%q,"description":%q,"example":1e2}`, name, version, description))
		digest := sha256.Sum256(definition)
		return publication.RegistrySnapshot{
			ID: fmt.Sprintf("00000000-0000-7000-8000-%012d", number), TenantID: tenant, Host: host,
			Audience: publication.AudienceAnonymous, RegistryProfile: publication.RegistryPublicationProfile,
			Generation: int64(generation), State: publication.SnapshotCandidate, ETag: `"candidate"`, CreatedAt: created,
			Members: []publication.RegistryMember{{
				Name: name, Version: version, Digest: "sha256:" + hex.EncodeToString(digest[:]), Definition: definition,
				ReleaseID: "00000000-0000-7000-8000-000000001971", ListingRevisionID: "00000000-0000-7000-8000-000000001972",
				VersionRevisionID: "00000000-0000-7000-8000-000000001973", RepresentationID: "00000000-0000-7000-8000-000000001974",
			}},
		}
	}
	insert := func(snapshot publication.RegistrySnapshot) error {
		raw, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		return execMCPRegistrySQL(ctx, db.worker, snapshot.TenantID, `
INSERT INTO publication_snapshots(id,tenant_id,host,document_family,profile_id,generation,state,etag,document,created_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, snapshot.ID, snapshot.TenantID, snapshot.Host, publication.RegistrySnapshotFamily,
			snapshot.RegistryProfile, snapshot.Generation, snapshot.State, snapshot.ETag, raw, snapshot.CreatedAt)
	}
	const activateSQL = `
UPDATE publication_snapshots SET state='active', activated_at=$3,
  document=jsonb_set(jsonb_set(document,'{state}','"active"'),'{activatedAt}',to_jsonb($3::timestamptz))
WHERE tenant_id=$1 AND id=$2`
	activate := func(pool *pgxpool.Pool, snapshot publication.RegistrySnapshot, at time.Time) error {
		return execMCPRegistrySQL(ctx, pool, snapshot.TenantID, activateSQL, snapshot.TenantID, snapshot.ID, at)
	}
	const retireSQL = `
UPDATE publication_snapshots SET state='retired',document=jsonb_set(document,'{state}','"retired"')
WHERE tenant_id=$1 AND id=$2`
	first := candidate(housekeepingTenantA, 1901, 1, "First sealed definition")
	rebind := candidate(housekeepingTenantA, 1902, 2, "Different sealed definition")
	addition := first.Members[0]
	addition.Name = "test.example/new"
	addition.Definition = []byte(strings.Replace(string(addition.Definition), name, addition.Name, 1))
	digest := sha256.Sum256(addition.Definition)
	addition.Digest = "sha256:" + hex.EncodeToString(digest[:])
	rebind.Members = append(rebind.Members, addition)
	foreign := candidate(housekeepingTenantB, 1903, 1, "Different tenant")
	for _, snapshot := range []publication.RegistrySnapshot{first, rebind, foreign} {
		if err := insert(snapshot); err != nil {
			t.Fatal(err)
		}
	}
	invalid := candidate(housekeepingTenantA, 1904, 3, "Wrong digest")
	invalid.Members[0].Digest = first.Members[0].Digest
	requireRegistryGuard(t, insert(invalid), "P0001", "differs from its digest")
	invalid = candidate(housekeepingTenantA, 1905, 3, "Duplicate name")
	invalid.Members = append(invalid.Members, invalid.Members[0])
	requireRegistryGuard(t, insert(invalid), "P0001", "member identity or order")

	at := created.Add(time.Second)
	requireRegistryGuard(t, activate(db.worker, first, at), "42501", "permission denied")
	requireRegistryGuard(t, execMCPRegistrySQL(ctx, db.worker, first.TenantID,
		`SELECT digest FROM mcp_registry_versions WHERE tenant_id=$1 AND host=$2`, first.TenantID, host), "42501", "permission denied")
	if err := activate(db.api, first, at); err != nil {
		t.Fatal(err)
	}
	_, err = withTenantTx(ctx, db.api, first.TenantID, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) (struct{}, error) {
		if _, err := tx.Exec(ctx, retireSQL, first.TenantID, first.ID); err != nil {
			return struct{}{}, err
		}
		_, err := tx.Exec(ctx, activateSQL, rebind.TenantID, rebind.ID, at)
		return struct{}{}, err
	})
	requireRegistryGuard(t, err, "P0001", "exact version is already bound")
	_, err = withTenantTx(ctx, db.api, first.TenantID, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) (bool, error) {
		var intact bool
		err := tx.QueryRow(ctx, `
SELECT EXISTS(SELECT id FROM publication_snapshots WHERE tenant_id=$1 AND id=$2 AND state='active')
   AND NOT EXISTS(SELECT name FROM mcp_registry_versions WHERE tenant_id=$1 AND host=$3 AND name=$4)`, first.TenantID, first.ID, host, addition.Name).Scan(&intact)
		if err == nil && !intact {
			err = fmt.Errorf("failed activation changed the pointer or reserved an unpublished version")
		}
		return intact, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := execMCPRegistrySQL(ctx, db.api, first.TenantID, retireSQL, first.TenantID, first.ID); err != nil {
		t.Fatal(err)
	}
	requireRegistryGuard(t, activate(db.api, rebind, at), "P0001", "exact version is already bound")
	requireRegistryGuard(t, activate(db.api, foreign, at), "P0001", "host is already bound")
	if err := activate(db.api, first, at.Add(time.Second)); err != nil {
		t.Fatalf("same bytes could not reactivate: %v", err)
	}
	requireRegistryGuard(t, execMCPRegistrySQL(ctx, db.api, first.TenantID,
		`UPDATE mcp_registry_versions SET digest=$3 WHERE tenant_id=$1 AND host=$2`, first.TenantID, host, rebind.Members[0].Digest), "42501", "permission denied")
	requireRegistryGuard(t, execMCPRegistrySQL(ctx, db.operator, first.TenantID,
		`DELETE FROM mcp_registry_versions WHERE tenant_id=$1 AND host=$2`, first.TenantID, host), "P0001", "immutable")

	_, err = withTenantTx(ctx, db.api, foreign.TenantID, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) (int, error) {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(tenant_id) FROM mcp_registry_hosts WHERE host=$1`, host).Scan(&count); err != nil {
			return 0, err
		}
		if count != 0 {
			return 0, fmt.Errorf("foreign tenant can read Registry host binding")
		}
		return count, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = withTenantTx(ctx, db.operator, first.TenantID, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) (bool, error) {
		var states, raw string
		if err := tx.QueryRow(ctx, `SELECT string_agg(state,',' ORDER BY generation) FROM publication_snapshots WHERE tenant_id=$1 AND host=$2`, first.TenantID, host).Scan(&states); err != nil {
			return false, err
		}
		if states != "active,candidate" {
			return false, fmt.Errorf("unexpected Registry snapshot states: %s", states)
		}
		if err := tx.QueryRow(ctx, `SELECT convert_from(decode(document->'members'->0->>'definition','base64'),'UTF8') FROM publication_snapshots WHERE tenant_id=$1 AND id=$2`, first.TenantID, first.ID).Scan(&raw); err != nil {
			return false, err
		}
		if raw != string(first.Members[0].Definition) {
			return false, fmt.Errorf("Registry definition bytes were rewritten")
		}
		records, more, err := scanRestorePublicationSnapshots(ctx, tx, first.TenantID, "", 1)
		if err != nil {
			return false, err
		}
		if !more || len(records) != 1 || records[0].finding != nil {
			return false, fmt.Errorf("restore check did not accept exact Registry snapshot: %+v", records)
		}
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("concurrent host claims", func(t *testing.T) {
		left := candidate(housekeepingTenantA, 1906, 1, "Tenant A")
		right := candidate(housekeepingTenantB, 1907, 1, "Tenant B")
		left.Host, right.Host = "concurrent.example.test", "concurrent.example.test"
		for _, snapshot := range []publication.RegistrySnapshot{left, right} {
			if err := insert(snapshot); err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		finished := make(chan error, 2)
		for _, snapshot := range []publication.RegistrySnapshot{left, right} {
			go func() {
				<-start
				finished <- activate(db.api, snapshot, at)
			}()
		}
		close(start)
		var succeeded int
		for range 2 {
			if err := <-finished; err == nil {
				succeeded++
			} else {
				requireRegistryGuard(t, err, "P0001", "host is already bound")
			}
		}
		if succeeded != 1 {
			t.Fatalf("host was claimed %d times", succeeded)
		}
	})
}

func TestPostgresRegistryReplacementWithdrawalIsAtomic(t *testing.T) {
	f := newMCPToolFixture(t)
	ctx := f.author(t)
	first := f.seed(t, 0, "Original release", "", false)
	control := f.seed(t, 1, "Unrelated release", "", false)
	const tenant = housekeepingTenantA
	const bundleHost = "catalog.example.com"
	store, err := NewPostgresPublicationStore(f.repo, bundleHost)
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte(t.Name()))
	manager, err := publication.NewManager(publication.Options{
		Records: f.service, Store: store, Clock: clock.Real{}, IDs: id.Generator{},
		BaseURL: "https://" + bundleHost, Host: bundleHost, PublisherDomain: bundleHost, CursorKey: key[:],
		ARDProfile: "ard-test", AICatalogProfile: "ai-test", Audience: publication.AudienceAuthenticated,
	})
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := manager.BuildCandidate(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	activateAt := bundle.CreatedAt.Add(time.Second)
	if _, err := store.Activate(ctx, tenant, bundle.ID, activateAt); err != nil {
		t.Fatal(err)
	}
	seedRegistry := func(record catalog.CatalogRecord, host string) string {
		t.Helper()
		definition := []byte(`{"name":"test.example/docs","version":"1.0.0"}`)
		digest := sha256.Sum256(definition)
		snapshotID, err := (id.Generator{}).New(bundle.CreatedAt)
		if err != nil {
			t.Fatal(err)
		}
		snapshot := publication.RegistrySnapshot{
			ID: snapshotID, TenantID: tenant, Host: host, Audience: publication.AudienceAnonymous, RegistryProfile: publication.RegistryPublicationProfile,
			Generation: 1, State: publication.SnapshotCandidate, ETag: `"candidate"`, CreatedAt: bundle.CreatedAt,
			Members: []publication.RegistryMember{{Name: "test.example/docs", Version: "1.0.0", ReleaseID: record.Release.ID,
				ListingRevisionID: record.ListingRevision.ID, VersionRevisionID: record.VersionRevision.ID,
				RepresentationID: record.VersionRevision.Representations[0].ID, Digest: "sha256:" + hex.EncodeToString(digest[:]), Definition: definition}},
		}
		raw, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if err := execMCPRegistrySQL(ctx, f.db.worker, tenant, `INSERT INTO publication_snapshots(id,tenant_id,host,document_family,profile_id,generation,state,etag,document,created_at)
			VALUES ($1,$2,$3,'mcp_registry',$4,1,'candidate',$5,$6,$7)`, snapshot.ID, tenant, host, snapshot.RegistryProfile, snapshot.ETag, raw, snapshot.CreatedAt); err != nil {
			t.Fatal(err)
		}
		if err := execMCPRegistrySQL(ctx, f.db.api, tenant, `UPDATE publication_snapshots SET state='active', activated_at=$3,
			document=jsonb_set(jsonb_set(document,'{state}','"active"'),'{activatedAt}',to_jsonb($3::timestamptz)) WHERE tenant_id=$1 AND id=$2`, tenant, snapshotID, activateAt); err != nil {
			t.Fatal(err)
		}
		return snapshotID
	}
	// This host is not in the application configuration.
	target := seedRegistry(first, "disabled.example.test")
	other := seedRegistry(control, "unrelated.example.test")
	listing, _, err := f.service.CreateListingRevision(ctx, first.Listing.ID, catalog.CreateListingRevisionInput{
		VersionRevisionID: first.VersionRevision.ID, PublisherID: f.publisher, DisplayName: "Replacement release", Description: "Processes documents", Visibility: catalog.VisibilityTenant,
	}, first.Listing.Revision)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := f.service.Submit(ctx, listing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.service.DecideSubmission(f.reviewer(t), sub.ID, "approve", "Review replacement", sub.Revision); err != nil {
		t.Fatal(err)
	}
	readState := func(snapshotID string) publication.SnapshotState {
		t.Helper()
		var state publication.SnapshotState
		if err := f.db.operator.QueryRow(ctx, `SELECT state FROM publication_snapshots WHERE tenant_id=$1 AND id=$2`, tenant, snapshotID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	if _, err := f.db.operator.Exec(ctx, `CREATE FUNCTION reject_registry_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NEW.action='publication.unpublished' AND NEW.details->'facts'->>'documentFamily'='mcp_registry' THEN RAISE EXCEPTION 'owned Registry audit rejection'; END IF; RETURN NEW;
		END $$; CREATE TRIGGER reject_registry_audit BEFORE INSERT ON audit_events FOR EACH ROW EXECUTE FUNCTION reject_registry_audit()`); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = f.service.Publish(ctx, listing.ID, catalog.PublishInput{SubmissionID: sub.ID}, listing.Revision)
	requireRegistryGuard(t, err, "P0001", "owned Registry audit rejection")
	prior, err := f.repo.GetRelease(ctx, tenant, first.Release.ID)
	if err != nil || prior.State != catalog.ReleasePublished || readState(target) != publication.SnapshotActive {
		t.Fatalf("audit failure changed original release or active Registry publication: %v %v", prior.State, err)
	}
	if _, err := f.db.operator.Exec(ctx, `DROP TRIGGER reject_registry_audit ON audit_events`); err != nil {
		t.Fatal(err)
	}
	_, replacement, previous, err := f.service.Publish(ctx, listing.ID, catalog.PublishInput{SubmissionID: sub.ID}, listing.Revision)
	if err != nil || previous == nil || previous.ID != first.Release.ID {
		t.Fatalf("publish replacement: previous=%+v err=%v", previous, err)
	}
	if readState(target) != publication.SnapshotRetired || readState(other) != publication.SnapshotActive || readState(bundle.ID) != publication.SnapshotActive {
		t.Fatal("replacement must retire only the affected Registry publication")
	}
	var parentAction, parentTarget string
	if err := f.db.operator.QueryRow(ctx, `SELECT parent.action,parent.target_id FROM audit_events withdrawal
		JOIN audit_events parent ON parent.tenant_id=withdrawal.tenant_id AND parent.id=(withdrawal.details->'facts'->>'originatingAuditId')::uuid
		WHERE withdrawal.tenant_id=$1 AND withdrawal.action='publication.unpublished' AND withdrawal.details->'facts'->>'documentFamily'='mcp_registry' AND withdrawal.target_id=$2`, tenant, target).Scan(&parentAction, &parentTarget); err != nil || parentAction != "listing_release.published" || parentTarget != replacement.ID {
		t.Fatalf("Registry withdrawal audit lost originating mutation: %q %q %v", parentAction, parentTarget, err)
	}
	if _, err := f.service.TransitionRelease(ctx, control.Release.ID, catalog.ReleaseDeprecated, "Deprecate release", "", nil, control.Release.Revision); err != nil {
		t.Fatal(err)
	}
	if readState(other) != publication.SnapshotActive {
		t.Fatal("deprecation must preserve the current Registry generation")
	}
	if _, err := f.service.TransitionRelease(ctx, control.Release.ID, catalog.ReleaseRevoked, "Revoke release", "", nil, control.Release.Revision+1); err != nil {
		t.Fatal(err)
	}
	if readState(other) != publication.SnapshotRetired {
		t.Fatal("explicit revocation must retire retained membership on an unconfigured host")
	}
	current, err := f.service.GetCatalogRecord(ctx, replacement.ID)
	if err != nil {
		t.Fatal(err)
	}
	domainTarget := seedRegistry(current, "domain.example.test")
	publisher, err := f.repo.GetPublisher(ctx, tenant, f.publisher)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.RevokePublisherPublicationDomain(ctx, publisher.ID, bundleHost, "Withdraw approved domain", publisher.Revision); err != nil {
		t.Fatal(err)
	}
	if readState(domainTarget) != publication.SnapshotRetired {
		t.Fatal("domain revocation must retire matching retained Registry membership")
	}
}

func execMCPRegistrySQL(ctx context.Context, pool *pgxpool.Pool, tenant, query string, args ...any) error {
	_, err := withTenantTx(ctx, pool, tenant, pgx.TxOptions{}, func(tx pgx.Tx) (struct{}, error) {
		_, err := tx.Exec(ctx, query, args...)
		return struct{}{}, err
	})
	return err
}

func requireRegistryGuard(t *testing.T, err error, code, message string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code || !strings.Contains(pgErr.Message, message) {
		t.Fatalf("expected Registry guard %s (%s), got %v", code, message, err)
	}
}
