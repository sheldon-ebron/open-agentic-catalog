//go:build integration

package functional_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
)

func qualifyAIRRefresh(ctx context.Context, f processSourceFixture, peer *sourcePeer) {
	t := f.t
	t.Helper()
	const (
		path         = "/air-refresh"
		contextPath  = "/air-refresh-context"
		assistant    = "air-refresh-assistant"
		kept         = "air-refresh-kept"
		assistantAIR = "urn:air:fixture.example:private:" + assistant
		slashAIR     = "urn:air:fixture.example:private/" + assistant
		keptAIR      = "urn:air:fixture.example:private:" + kept
	)
	const contextMediaType = "application/ld+json"
	entry := func(identifier, name string) string {
		return fmt.Sprintf(`"identifier":%q,"displayName":%q,"tags":[%q],"type":"application/a2a-agent-card+json","data":{"name":%q}`, identifier, name, name, name)
	}
	colon := "{" + entry(assistantAIR, assistant) + "}"
	slash := "{" + entry(slashAIR, assistant) + "}"
	stable := fmt.Sprintf(`{"@context":%q,%s}`, f.peer+contextPath, entry(keptAIR, kept))
	peer.set(contextPath, sourcePeerReply{status: http.StatusOK, mediaType: contextMediaType, manifest: `{"@context":{"unused":"https://fixture.invalid/v1#unused"}}`})
	peer.set(path, sourcePeerReply{status: http.StatusOK, manifest: `{"entries":[` + colon + "," + slash + "," + stable + "]}"})
	source := f.newSource(ctx, path, catalog.KindAgent)
	before := syncCompleteSourceSnapshot(ctx, f, source, "air-refresh-before")
	if before.MemberCount != 3 || before.Withdrawn != 0 {
		t.Fatalf("initial snapshot has %d members and %d withdrawals", before.MemberCount, before.Withdrawn)
	}
	f.index(ctx, assistant, 1)
	keptGroup := f.index(ctx, kept, 1).Items[0].ID

	peer.set(contextPath, sourcePeerReply{status: http.StatusOK, mediaType: contextMediaType, manifest: `{"@context":{"unused":"https://fixture.invalid/v2#unused"}}`})
	peer.set(path, sourcePeerReply{status: http.StatusOK, manifest: `{"entries":[` + slash + "," + stable + "]}"})
	source = f.readSource(ctx, source.ID)
	after := syncCompleteSourceSnapshot(ctx, f, source, "air-refresh-after")
	if after.MemberCount != 2 || after.Withdrawn != 3 {
		t.Fatalf("refresh has %d members and %d withdrawals", after.MemberCount, after.Withdrawn)
	}
	f.index(ctx, assistant, 0)
	if indexed := f.index(ctx, kept, 1).Items[0]; keptGroup == "" || indexed.ID != keptGroup {
		t.Fatal("replacing the retained observation changed its indexed identity")
	}

	var comparison federation.SnapshotComparison
	comparisonPath := "/api/v1/federation/snapshots/" + before.ID + "/comparison?otherSnapshotId=" + after.ID
	decodeProcessJSON(t, f.request(ctx, f.api, http.MethodGet, comparisonPath, "local-admin", "", http.StatusOK), &comparison)
	var oldRaw, newRaw *federation.SnapshotEntryChange
	var changed, removed bool
	for i := range comparison.Items {
		row := &comparison.Items[i]
		switch {
		case row.Change == "absent" && row.Before != nil && row.Before.Identifier == assistantAIR:
			removed = row.Before.Occurrence.NormalizedEntryDigest != ""
		case row.Change == "changed" && row.Before != nil && row.After != nil && row.Before.Identifier == keptAIR:
			prior, next := row.Before.Occurrence, row.After.Occurrence
			changed = row.After.Identifier == keptAIR && prior.ExactEntryDigest == next.ExactEntryDigest &&
				prior.NormalizationInputDigest != "" && next.NormalizationInputDigest != "" &&
				prior.NormalizationInputDigest != next.NormalizationInputDigest && row.Before.IdentityDigest != row.After.IdentityDigest
		case row.Change == "absent" && row.Before != nil && row.Before.Identifier == "":
			oldRaw = row
		case row.Change == "added" && row.After != nil && row.After.Identifier == "":
			newRaw = row
		default:
			t.Fatalf("unexpected saved snapshot change: %+v", row)
		}
	}
	if len(comparison.Items) != 4 || !changed || !removed || oldRaw == nil || newRaw == nil {
		t.Fatalf("comparison did not distinguish normalized absence, replacement, and raw evidence: %+v", comparison)
	}
	prior, next := oldRaw.Before.Occurrence, newRaw.After.Occurrence
	if !prior.EvidenceComplete || !next.EvidenceComplete || prior.NormalizedEntryDigest != "" || next.NormalizedEntryDigest != "" ||
		prior.ExactEntryDigest == "" || prior.ExactEntryDigest != next.ExactEntryDigest || prior.RetrievalDigest == next.RetrievalDigest ||
		prior.EntryLocation != "/entries/1" || next.EntryLocation != "/entries/0" || prior.ObservationID == next.ObservationID {
		t.Fatalf("slash spelling did not retain two distinct exact occurrences: before=%+v after=%+v", prior, next)
	}
	for _, row := range []*federation.SnapshotEntryChange{oldRaw, newRaw} {
		member := row.Before
		if member == nil {
			member = row.After
		}
		entry := member.Occurrence
		if key := "entry:" + entry.RetrievalDigest + ":" + entry.EntryLocation + ":" + entry.ExactEntryDigest; row.SourceKey != key {
			t.Fatalf("slash entry source key = %q, want %q", row.SourceKey, key)
		}
		raw := f.request(ctx, f.api, http.MethodGet, "/api/v1/observations/"+entry.ObservationID+"/raw", "local-admin", "", http.StatusOK)
		if string(raw) != slash {
			t.Fatal("retained raw bytes differ from the peer's slash entry")
		}
	}
}

func qualifyAICatalogProfileRefresh(ctx context.Context, f processSourceFixture, peer *sourcePeer) {
	t := f.t
	t.Helper()
	const path = "/air-refresh-ai-catalog"
	const original = "ai-profile-original"
	const replacement = "ai-profile-replacement"
	document := func(wireVersion, name string) sourcePeerReply {
		return sourcePeerReply{status: http.StatusOK, mediaType: "application/ai-catalog+json", manifest: fmt.Sprintf(
			`{"specVersion":%q,"entries":[{"identifier":%q,"type":"application/a2a-agent-card+json","displayName":%q,"version":"1.0","tags":[%q],"url":"https://resource.invalid/same-card"}]}`,
			wireVersion, "urn:air:fixture.example:private:"+name, name, name,
		)}
	}
	peer.set(path, document("1.0", original))
	source := f.newSource(ctx, path, catalog.KindAgent)
	if source.Type != federation.SourceAICatalog || source.ProfileID != "ai-catalog-1.0-b062278" {
		t.Fatalf("AI Catalog did not onboard with the pinned profile: %s/%s", source.Type, source.ProfileID)
	}
	before := syncCompleteSourceSnapshot(ctx, f, source, "ai-profile-baseline")
	if before.MemberCount != 1 || before.Withdrawn != 0 {
		t.Fatalf("baseline has %d members and %d withdrawals", before.MemberCount, before.Withdrawn)
	}
	first := f.index(ctx, original, 1).Items[0]
	if first.Indexed.PresentationSourceID != source.ID || first.Indexed.PresentationSourceRevision != source.Revision || first.Indexed.NormalizedEntryDigest == "" {
		t.Fatal("baseline result did not carry the approved Source revision and normalized evidence")
	}

	// Change only the wire version on the already-approved Source.
	unsupported := document("0.9", original)
	peer.set(path, unsupported)
	contacts := len(peer.observed(path))
	f.awaitSync(ctx, f.syncSource(ctx, source, "ai-profile-unsupported"), jobs.StateDeadLetter, jobs.FailureInvalidInput)
	if len(peer.observed(path)) != contacts+1 {
		t.Fatal("unsupported document did not produce exactly one retrieval")
	}
	current := f.readSource(ctx, source.ID)
	if current.Revision != source.Revision || current.ProfileID != source.ProfileID || current.LastCompleteSnapshotID != before.ID {
		t.Fatal("unsupported document changed the selected profile or the last complete snapshot")
	}
	var history struct{ Items []federation.Snapshot }
	decodeProcessJSON(t, f.request(ctx, f.api, http.MethodGet, "/api/v1/federation/sources/"+source.ID+"/snapshots", "local-admin", "", http.StatusOK), &history)
	failure := slices.IndexFunc(history.Items, func(snapshot federation.Snapshot) bool { return snapshot.State == federation.SnapshotFailed })
	if len(history.Items) != 2 || failure < 0 {
		t.Fatal("expected the complete snapshot and one failed attempt in retained history")
	}
	failed := history.Items[failure]
	if failed.SourceID != source.ID || failed.SourceRevision != source.Revision || failed.EnumerationComplete || failed.WithdrawalAuthority ||
		failed.MemberCount != 0 || failed.Added != 0 || failed.Updated != 0 || failed.Withdrawn != 0 ||
		!slices.ContainsFunc(failed.Findings, func(finding catalog.Finding) bool { return finding.Code == "SOURCE_SYNC_FAILED" }) {
		t.Fatalf("unsupported version acquired complete membership or lost its failure finding: %+v", failed)
	}
	retrievalDigest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(unsupported.manifest)))
	successfulRetrievals := 0
	for _, retrieval := range failed.Retrievals {
		if retrieval.Status != http.StatusOK {
			continue
		}
		successfulRetrievals++
		if !retrieval.ReceivedBody || retrieval.Reused || retrieval.ProfileID != source.ProfileID || retrieval.RepresentationDigest != retrievalDigest {
			t.Fatalf("failed attempt retained different successful retrieval evidence: %+v", retrieval)
		}
	}
	if successfulRetrievals != 1 {
		t.Fatalf("failed attempt recorded %d successful retrievals, want the exact unsupported document once", successfulRetrievals)
	}
	var observations, occurrences int
	err := f.owner.QueryRow(ctx, `SELECT
(SELECT count(*) FROM observations WHERE tenant_id=$1 AND source_id=$2),
(SELECT count(*) FROM observation_occurrences WHERE tenant_id=$1 AND source_id=$2)`, f.tenantID, source.ID).Scan(&observations, &occurrences)
	if err != nil || observations != 1 || occurrences != 1 {
		t.Fatalf("unsupported version changed retained entries: observations=%d occurrences=%d err=%v", observations, occurrences, err)
	}
	if retained := f.index(ctx, original, 1).Items[0]; retained.ID != first.ID || retained.Indexed.NormalizedEntryDigest != first.Indexed.NormalizedEntryDigest {
		t.Fatal("failed refresh replaced the previously indexed result")
	}

	peer.set(path, document("1.0", replacement))
	recovered := syncCompleteSourceSnapshot(ctx, f, current, "ai-profile-recovered")
	if recovered.MemberCount != 1 || recovered.Added != 1 || recovered.Withdrawn != 1 {
		t.Fatalf("recovery has %d members, %d additions, and %d withdrawals", recovered.MemberCount, recovered.Added, recovered.Withdrawn)
	}
	f.index(ctx, original, 0)
	f.index(ctx, replacement, 1)
}

func syncCompleteSourceSnapshot(ctx context.Context, f processSourceFixture, source federation.Source, key string) federation.Snapshot {
	t := f.t
	t.Helper()
	job := f.awaitSync(ctx, f.syncSource(ctx, source, key), jobs.StateSucceeded, "")
	updated := f.readSource(ctx, source.ID)
	if updated.LastCompleteSnapshotID == "" || updated.LastCompleteSnapshotID == source.LastCompleteSnapshotID ||
		job.Result == nil || job.Result.SnapshotID != updated.LastCompleteSnapshotID {
		t.Fatalf("sync %s failed to advance the complete snapshot pointer", key)
	}
	var snapshot federation.Snapshot
	path := "/api/v1/federation/snapshots/" + updated.LastCompleteSnapshotID
	decodeProcessJSON(t, f.request(ctx, f.api, http.MethodGet, path, "local-admin", "", http.StatusOK), &snapshot)
	if snapshot.SourceID != source.ID || snapshot.SourceRevision != source.Revision || snapshot.State != federation.SnapshotComplete ||
		!snapshot.EnumerationComplete || !snapshot.WithdrawalAuthority {
		t.Fatalf("sync %s did not record complete authoritative membership at source revision %d", key, source.Revision)
	}
	return snapshot
}
