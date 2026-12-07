package federation

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/adapter"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
)

type versionAdoptionReadStore struct {
	Store
	failure error
	stage   string
	reads   []string
}

func (s *versionAdoptionReadStore) GetObservationMetadata(ctx context.Context, tenant, observation string) (Observation, error) {
	s.reads = append(s.reads, "metadata "+observation)
	return s.Store.GetObservationMetadata(ctx, tenant, observation)
}

func (s *versionAdoptionReadStore) GetObservation(ctx context.Context, tenant, observation string) (Observation, error) {
	s.reads = append(s.reads, "observation")
	return s.Store.GetObservation(ctx, tenant, observation)
}

func (s *versionAdoptionReadStore) GetSource(ctx context.Context, tenant, source string) (Source, error) {
	s.reads = append(s.reads, "source")
	return s.Store.GetSource(ctx, tenant, source)
}

func (s *versionAdoptionReadStore) GetObservationOccurrence(ctx context.Context, tenant, observation, snapshot, retrieval, location string) (ObservationOccurrence, error) {
	s.reads = append(s.reads, "occurrence")
	if s.stage == "occurrence" {
		return ObservationOccurrence{}, s.failure
	}
	return s.Store.GetObservationOccurrence(ctx, tenant, observation, snapshot, retrieval, location)
}

func (s *versionAdoptionReadStore) GetSnapshot(ctx context.Context, tenant, snapshot string) (Snapshot, error) {
	s.reads = append(s.reads, "snapshot")
	if s.stage == "snapshot" {
		return Snapshot{}, s.failure
	}
	return s.Store.GetSnapshot(ctx, tenant, snapshot)
}

func (s *versionAdoptionReadStore) ObservationGroupConflicts(ctx context.Context, tenant, identifier, version string, versionPresent bool, sources []string) (bool, map[string]bool, error) {
	s.reads = append(s.reads, "conflicts")
	return s.Store.ObservationGroupConflicts(ctx, tenant, identifier, version, versionPresent, sources)
}

type versionAdoptionPort struct {
	recordingObservationAdopter
	proof  func(string, string) (catalog.AdoptionProvenance, error)
	append func(context.Context, catalog.ExternalVersionAdoptionInput) (catalog.ExternalVersionAdoption, error)
}

func (p *versionAdoptionPort) AdoptionVersionProof(_ context.Context, resource, revision string) (catalog.Resource, catalog.ResourceVersion, catalog.AdoptionProvenance, error) {
	proof, err := p.proof(resource, revision)
	return catalog.Resource{}, catalog.ResourceVersion{}, proof, err
}

func (p *versionAdoptionPort) AdoptExternalVersion(ctx context.Context, input catalog.ExternalVersionAdoptionInput) (catalog.ExternalVersionAdoption, error) {
	return p.append(ctx, input)
}

func TestVersionAdoptionStopsOnProvenanceFailureOrChangedSource(t *testing.T) {
	const resourceID = "00000000-0000-7000-8000-000000000033"
	const priorRevisionID = "00000000-0000-7000-8000-000000000034"
	const identifier = "urn:air:source.example:agents:example"
	for _, mode := range []string{"unchanged", "prior proof", "occurrence", "snapshot", "source revision changed"} {
		t.Run(mode, func(t *testing.T) {
			manager, store, _, _, source, _ := newChangePreviewTest(t)
			ctx := auditEvidenceContext()
			const oldID = "00000000-0000-7000-8000-000000000030"
			const newID = "00000000-0000-7000-8000-000000000031"
			const snapshotID = "00000000-0000-7000-8000-000000000032"
			old := indexedSearchObservation(source.ID, identifier, "Example", observationDigest([]byte("previous")))
			old.ID, old.Version, old.Freshness = oldID, "prior", FreshWithdrawn
			old.SourceKey = sourceScopedObservationKey(identifier, old.Version, old.VersionPresent, "", "", "")
			store.observations[observationKey(old)] = old
			selected := indexedSearchObservation(source.ID, identifier, "Example", "")
			selected.ID, selected.Version, selected.SnapshotID = newID, "next", snapshotID
			selected.SourceKey = sourceScopedObservationKey(identifier, selected.Version, selected.VersionPresent, "", "", "")
			entry := sourceEntry{Identifier: identifier, Version: selected.Version, VersionPresent: true, Type: selected.MediaType, DisplayName: selected.SearchDisplayName, Data: json.RawMessage(`{"name":"Example","version":"next"}`)}
			raw, err := json.Marshal(entry)
			if err != nil {
				t.Fatal(err)
			}
			selected.RawEntry, selected.ExactEntryDigest = raw, observationDigest(raw)
			selected.NormalizedEntry, selected.NormalizedEntryDigest = normalizeObservationEntry(entry, identifier, selected.Kind)
			selected.IdentityDigest, selected.NormalizationProfile = selected.ExactEntryDigest, observationNormalizationProfile
			selected.FirstSeenAt, selected.LastSeenAt = source.UpdatedAt, source.UpdatedAt
			store.observations[observationKey(selected)] = selected
			store.snapshots[snapshotID] = Snapshot{ID: snapshotID, TenantID: source.TenantID, SourceID: source.ID, SourceRevision: source.Revision, State: SnapshotComplete, EnumerationComplete: true, MemberCount: 1, StartedAt: source.UpdatedAt, CompletedAt: &source.UpdatedAt}
			occ := ObservationOccurrence{ObservationID: selected.ID, SourceID: source.ID, SnapshotID: snapshotID, SourceRevision: source.Revision,
				RetrievalDigest: observationDigest([]byte("retained manifest")), EntryLocation: "/entries/0", ExactEntryDigest: selected.ExactEntryDigest,
				NormalizedEntryDigest: selected.NormalizedEntryDigest, EvidenceComplete: true, ObservedAt: source.UpdatedAt}
			store.occurrences[occurrenceKey(source.TenantID, occ)] = occ

			failure := errors.New("retained provenance unavailable")
			dispatches, commits := 0, 0
			reader := &versionAdoptionReadStore{Store: store, failure: failure, stage: mode}
			committed := catalog.ExternalVersionAdoption{
				ResourceID: resourceID,
				Version:    catalog.ResourceVersion{ID: "00000000-0000-7000-8000-000000000035", TenantID: source.TenantID, ResourceID: resourceID, Version: selected.Version},
			}
			manager.versionAdoptionEnabled = true
			manager.store = reader
			manager.adopter = &versionAdoptionPort{
				proof: func(resource, revision string) (catalog.AdoptionProvenance, error) {
					reader.reads = append(reader.reads, "proof")
					if resource != resourceID || revision != priorRevisionID {
						t.Fatalf("adoption requested the wrong prior proof: %q %q", resource, revision)
					}
					if mode == "prior proof" {
						return catalog.AdoptionProvenance{}, failure
					}
					return catalog.AdoptionProvenance{ObservationID: old.ID, SourceID: source.ID}, nil
				},
				append: func(ctx context.Context, input catalog.ExternalVersionAdoptionInput) (catalog.ExternalVersionAdoption, error) {
					dispatches++
					p := input.Selection.Provenance
					if input.ResourceID != resourceID || input.PriorVersionRevisionID != priorRevisionID ||
						input.Selection.SourceAdmissionRevision != source.Revision || p.ObservationID != newID || p.SourceID != source.ID ||
						p.SnapshotID != snapshotID || p.RetrievalDigest != occ.RetrievalDigest || p.EntryLocation != occ.EntryLocation || p.ExactEntryDigest != selected.ExactEntryDigest {
						t.Fatalf("authoring received an unbound adoption selection: %+v", input)
					}
					if mode == "source revision changed" {
						changed := source
						changed.Revision++
						store.sources[source.ID] = changed
					}
					err := input.Selection.AdmitCommit(ctx, func(context.Context) error {
						commits++
						return nil
					})
					if err != nil {
						return catalog.ExternalVersionAdoption{}, err
					}
					return committed, nil
				},
			}

			result, err := manager.AdoptVersion(ctx, resourceID, AdoptVersionInput{ObservationID: newID, SnapshotID: snapshotID, RetrievalDigest: occ.RetrievalDigest, EntryLocation: occ.EntryLocation, PriorVersionRevisionID: priorRevisionID})
			wantReads := []string{"proof", "metadata " + newID, "metadata " + oldID, "observation", "source", "occurrence", "snapshot", "conflicts", "source"}
			switch mode {
			case "prior proof":
				wantReads = wantReads[:1]
			case "occurrence":
				wantReads = wantReads[:6]
			case "snapshot":
				wantReads = wantReads[:7]
			}
			if !slices.Equal(reader.reads, wantReads) {
				t.Fatalf("adoption reads=%v, want=%v, error=%v", reader.reads, wantReads, err)
			}
			switch mode {
			case "unchanged":
				if err != nil || dispatches != 1 || commits != 1 || !reflect.DeepEqual(result, committed) {
					t.Fatalf("valid exact provenance did not return commit result: %+v, %v, dispatches=%d commits=%d", result, err, dispatches, commits)
				}
			case "source revision changed":
				if catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed || dispatches != 1 || commits != 0 || !reflect.DeepEqual(result, catalog.ExternalVersionAdoption{}) {
					t.Fatalf("changed source did not fence the commit: %v, dispatches=%d commits=%d", err, dispatches, commits)
				}
			default:
				if !errors.Is(err, failure) || dispatches != 0 || commits != 0 || !reflect.DeepEqual(result, catalog.ExternalVersionAdoption{}) {
					t.Fatalf("failed provenance read reached authoring: %v, dispatches=%d commits=%d", err, dispatches, commits)
				}
			}
		})
	}
}

func TestVersionAdoptionUsesHistoricalProofAndCurrentPolicy(t *testing.T) {
	const endpoint = "https://source.example/ard.json"
	store := NewMemoryStore()
	clk := clock.NewFake(time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))
	repo := catalog.NewMemoryRepository()
	store.BindLocalCatalog(repo)
	key := sha256.Sum256([]byte(t.Name()))
	service, err := catalog.NewService(catalog.Options{Repository: repo, Clock: clk, IDs: id.Generator{}, Validator: adapter.NewRegistry(), CursorKey: key[:], Policy: "version-test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := identityfixture.WithActor(t.Context(), identity.Actor{TenantID: "00000000-0000-7000-8000-000000000001", Subject: "curator", RealmID: "00000000-0000-7000-8000-000000000090", MembershipID: "00000000-0000-7000-8000-000000000091", ActorType: identity.ActorHuman, Roles: []identity.Role{identity.RoleTenantAdmin}})
	ns, err := service.CreateNamespace(ctx, catalog.CreateNamespaceInput{Slug: "adopt", DisplayName: "Adopt"})
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := service.CreatePublisher(ctx, catalog.CreatePublisherInput{DisplayName: "Local", Domains: []string{"source.example"}})
	if err != nil {
		t.Fatal(err)
	}
	outbound := &routingFetcher{results: map[string]fetcher.Result{}}
	set := func(label string) {
		outbound.results["GET "+endpoint] = fetcher.Result{FinalURL: endpoint, RequestedURL: endpoint, Status: 200, MediaType: "application/ard+json", Body: []byte(fmt.Sprintf(`{"entries":[{"identifier":"urn:air:source.example:agents:versioned","version":%q,"displayName":"Upstream","description":"Metadata","type":"application/a2a-agent-card+json","data":{"name":"Upstream","version":%q}}]}`, label, label)), FetchedAt: clk.Now()}
	}
	set("old-opaque")
	manager, err := NewManager(store, outbound, clk, id.Generator{}, WithObservationAdopter(service), WithVersionAdoption(true))
	if err != nil {
		t.Fatal(err)
	}

	inspection, err := manager.Inspect(ctx, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	source, err := manager.Connect(ctx, ConnectInput{InspectionID: inspection.ID, DisplayName: "Upstream", Scope: Scope{Kinds: []catalog.Kind{catalog.KindAgent}}, RetrievalMode: RetrievalIndexed, Reason: "Unit fixture"})
	if err != nil {
		t.Fatal(err)
	}
	selected := func(label string) (Observation, ObservationOccurrence) {
		t.Helper()
		clk.Advance(time.Second)
		set(label)
		if _, err := manager.Sync(ctx, source.ID); err != nil {
			t.Fatal(err)
		}
		obs, _, err := store.ListCurrentObservations(ctx, "00000000-0000-7000-8000-000000000001", source.ID, 10)
		if err != nil || len(obs) != 1 {
			t.Fatal(obs, err)
		}
		o, _, err := store.ListObservationOccurrences(ctx, "00000000-0000-7000-8000-000000000001", obs[0].ID, 10)
		if err != nil || len(o) != 1 {
			t.Fatal(o, err)
		}
		return obs[0], o[0]
	}
	old, occ := selected("old-opaque")
	first, err := manager.AdoptObservation(ctx, old.ID, AdoptInput{NamespaceID: ns.ID, PublisherID: publisher.ID, SnapshotID: occ.SnapshotID, RetrievalDigest: occ.RetrievalDigest, EntryLocation: occ.EntryLocation})
	if err != nil {
		t.Fatal(err)
	}
	next, occ := selected("next-opaque")
	before, err := store.GetObservation(ctx, "00000000-0000-7000-8000-000000000001", old.ID)
	if err != nil || before.Freshness != FreshWithdrawn {
		t.Fatal("old entry not withdrawn", err)
	}
	target, err := manager.VersionAdoptionTarget(ctx, next.ID)
	if err != nil || target.ResourceID != first.Resource.ID {
		t.Fatal(target, err)
	}
	contacts := len(outbound.requests)
	rows, err := manager.UpstreamChanges(ctx, UpstreamChangesQuery{Check: "all", Limit: 1})
	if err != nil || len(rows) != 1 || rows[0].Target != target || rows[0].Occurrence != occ || contacts != len(outbound.requests) {
		t.Fatal("inventory changed source contacts or exact selection", rows, err)
	}
	// A harmless policy revision does not rewrite selected provenance revision 1.
	changed := store.sources[source.ID]
	changed.Revision++
	store.sources[source.ID] = changed
	input := AdoptVersionInput{ObservationID: next.ID, SnapshotID: occ.SnapshotID, RetrievalDigest: occ.RetrievalDigest, EntryLocation: occ.EntryLocation, PriorVersionRevisionID: target.PriorVersionRevisionID}
	result, err := manager.AdoptVersion(ctx, target.ResourceID, input)
	if err != nil || result.VersionRevision.Adoption.SourceRevision != 1 || result.Version.Version != "next-opaque" {
		t.Fatal("historical proof/current admission", result, err)
	}
	if _, err := manager.AdoptVersion(ctx, target.ResourceID, input); catalog.ErrorCodeOf(err) != catalog.CodeConflict {
		t.Fatal("duplicate", err)
	}
	for _, mutation := range []string{"same-label", "wrong-source"} {
		selected := next
		switch mutation {
		case "same-label":
			selected.Version = old.Version
		case "wrong-source":
			selected.SourceID = "other"
		}
		proof := catalog.AdoptionProvenance{ObservationID: old.ID, SourceID: source.ID}
		if err := manager.admitPriorVersion(ctx, "00000000-0000-7000-8000-000000000001", proof, selected); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
			t.Fatal(mutation, err)
		}
	}

	original := store.observations[observationKey(next)]
	unversioned := original
	unversioned.VersionPresent = false
	store.observations[observationKey(next)] = unversioned
	if _, err := manager.AdoptVersion(ctx, target.ResourceID, input); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatal("unversioned admitted", err)
	}
	store.observations[observationKey(next)] = original
	changed.Scope.ExcludedIdentifiers = []string{next.Identifier}
	store.sources[source.ID] = changed
	if _, err := manager.AdoptVersion(ctx, target.ResourceID, input); catalog.ErrorCodeOf(err) != catalog.CodePreconditionFailed {
		t.Fatal("exclusion", err)
	}
	disabled, err := NewManager(store, outbound, clk, id.Generator{}, WithObservationAdopter(service))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := disabled.AdoptVersion(ctx, target.ResourceID, input); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatal("default enabled", err)
	}
	if _, err := disabled.VersionAdoptionTarget(ctx, next.ID); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatal("disabled target leaked", err)
	}
	reader := identityfixture.WithActor(context.Background(), identity.Actor{TenantID: "00000000-0000-7000-8000-000000000001", Subject: "reader", Roles: []identity.Role{identity.RoleReader}})
	if _, err := manager.AdoptVersion(reader, target.ResourceID, input); catalog.ErrorCodeOf(err) != catalog.CodeForbidden {
		t.Fatal("reader appended", err)
	}
	if (*Manager)(nil).VersionAdoptionEnabled() {
		t.Fatal("nil manager enabled")
	}
}
