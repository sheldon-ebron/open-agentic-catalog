package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/events"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
)

func TestRegistryCheckpointPageBindsSavedCursorAndInventory(t *testing.T) {
	t.Parallel()
	const endpoint = "https://registry.example/ard/agents"
	const entry = `{"identifier":"urn:air:registry.example:default:two","displayName":"Two","type":"application/a2a-agent-card+json","data":{"name":"Two"}}`
	at := time.Date(2026, 9, 1, 11, 0, 0, 0, time.UTC)
	total := 2
	for _, test := range []struct {
		name, body, finalURL string
		code                 catalog.ErrorCode
		fetchErr             error
		fetchOffset          time.Duration
	}{
		{name: "terminal", body: `{"items":[` + entry + `],"total":2}`, fetchOffset: time.Second},
		{name: "omitted repeat total", body: `{"items":[` + entry + `]}`, fetchOffset: time.Second},
		{name: "fetch clock behind checkpoint", body: `{"items":[` + entry + `],"total":2}`, fetchOffset: -time.Second},
		{name: "inconsistent total", body: `{"items":[` + entry + `],"total":3}`, code: catalog.CodeInvalidArgument},
		{name: "malformed items", body: `{"items":null}`, code: catalog.CodeInvalidArgument},
		{name: "premature termination", body: `{"items":[],"total":2}`, code: catalog.CodeInvalidArgument},
		{name: "late continuation", body: `{"items":[` + entry + `],"total":2,"pageToken":"more"}`, code: catalog.CodeInvalidArgument},
		{name: "changed path", body: `{"items":[` + entry + `],"total":2}`, finalURL: endpoint + "/moved", code: catalog.CodePreconditionFailed},
		{name: "changed credential", fetchErr: fetcher.ErrCredentialChanged, code: catalog.CodeSourcePolicyDenied},
		{name: "egress denied", fetchErr: fetcher.ErrPolicyDenied, code: catalog.CodeSourcePolicyDenied},
		{name: "oversized response", fetchErr: fetcher.ErrResponseTooLarge, code: catalog.CodeWorkLimitExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			outbound := &automaticFetcher{fetch: func(request fetcher.Request, _ int) (fetcher.Result, error) {
				if want := endpoint + "?pageSize=100&pageToken=cursor%2B%2F%3D"; request.URL != want {
					t.Fatalf("page request did not reuse the saved opaque cursor: %q", request.URL)
				}
				if !request.RejectRedirects || !request.RejectOriginChanges || request.MaxResponseBytes != registryPageBytes || request.ETag != "" || !request.RedactQueryInErrors {
					t.Fatalf("page request lost its egress or conditional bounds: %+v", request)
				}
				return fetcher.Result{Status: http.StatusOK, MediaType: "application/json", Body: []byte(test.body), FinalURL: test.finalURL, FetchedAt: at.Add(test.fetchOffset)}, test.fetchErr
			}}
			manager, err := NewManager(NewMemoryStore(), outbound, clock.NewFake(at), id.Generator{})
			if err != nil {
				t.Fatal(err)
			}
			source := Source{ID: "source", TenantID: "tenant", Revision: 7, Type: SourceRegistry, ProfileID: ardProfileID,
				RegistryListURL: endpoint, PolicyDigest: federationTestPolicyDigest, Scope: Scope{Kinds: []catalog.Kind{catalog.KindAgent}}}
			checkpoint := RegistryCheckpoint{SnapshotID: "snapshot", StartedAt: at, Pages: 1, Observed: 1, ExpectedTotal: &total, NextToken: "cursor+/="}
			page, err := manager.readRegistryCheckpointPage(t.Context(), source, checkpoint)
			if test.code != "" {
				if err == nil || catalog.ErrorCodeOf(err) != test.code {
					t.Fatalf("page error = %v, want %s", err, test.code)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(outbound.requests) != 1 || page.Number != 2 || page.NextToken != "" || page.Observed != 1 || len(page.Members) != 1 || page.ExpectedTotal == nil || *page.ExpectedTotal != total {
				t.Fatalf("unexpected terminal page: %+v", page)
			}
			member := page.Members[0]
			if member.Occurrence.EntryLocation != "/items/0" || member.Occurrence.RetrievalDigest != page.Evidence.RepresentationDigest ||
				!member.Occurrence.ObservedAt.Equal(at.Add(max(0, test.fetchOffset))) ||
				!page.Evidence.FetchedAt.Equal(member.Occurrence.ObservedAt) || member.Occurrence.SourceRevision != source.Revision {
				t.Fatalf("page lost its occurrence evidence: %+v", member.Occurrence)
			}
		})
	}
}

type registryChunkStore struct {
	*MemoryStore
	current       RegistryCheckpoint
	pages         []RegistryCheckpointPage
	opened        []RegistryCheckpoint
	reservations  int
	deferrals     int
	retryAfter    time.Duration
	retryDeadline time.Time
	retryDelay    time.Duration
	checkpointErr error
	openErr       error
	reserveErr    error
	saveErr       error
	deferErr      error
	loadErr       error
	loads         int
	commits       int
}

func (s *registryChunkStore) HasRegistryCheckpoint(context.Context, Source) (bool, error) {
	return s.current.SnapshotID != "", s.checkpointErr
}

func (s *registryChunkStore) OpenRegistryCheckpoint(_ context.Context, _ Source, initial RegistryCheckpoint) (RegistryCheckpoint, error) {
	s.opened = append(s.opened, initial)
	if s.current.SnapshotID == "" {
		s.current = initial
	}
	return s.current, s.openErr
}

func (s *registryChunkStore) ReserveRegistryRequest(_ context.Context, _ Source, cp RegistryCheckpoint) error {
	if cp != s.current {
		return errors.New("request reservation used stale checkpoint")
	}
	if s.reserveErr != nil {
		return s.reserveErr
	}
	s.reservations++
	s.current.Requests++
	return nil
}

func (s *registryChunkStore) SaveRegistryPage(_ context.Context, _ Source, cp RegistryCheckpoint, page RegistryCheckpointPage) error {
	if cp != s.current || page.Number != cp.Pages+1 {
		return errors.New("page save used stale checkpoint")
	}
	if s.saveErr != nil {
		return s.saveErr
	}
	s.pages = append(s.pages, page)
	s.current.Pages++
	s.current.Observed += page.Observed
	s.current.NextToken = page.NextToken
	s.current.ExpectedTotal = page.ExpectedTotal
	s.current.Terminal = page.NextToken == ""
	return nil
}

func (s *registryChunkStore) DeferRegistryRequest(_ context.Context, _ Source, cp RegistryCheckpoint, _, deadline time.Time, after time.Duration) (time.Duration, error) {
	if cp != s.current {
		return 0, errors.New("retry used stale checkpoint")
	}
	s.deferrals++
	s.retryAfter, s.retryDeadline = after, deadline
	return s.retryDelay, s.deferErr
}

func (s *registryChunkStore) LoadRegistrySnapshot(_ context.Context, _ Source, cp RegistryCheckpoint) ([]Observation, []RetrievalEvidence, error) {
	s.loads++
	if !cp.Terminal || cp != s.current {
		return nil, nil, errors.New("loaded uncommitted checkpoint")
	}
	var members []Observation
	var evidence []RetrievalEvidence
	for _, page := range s.pages {
		members = append(members, page.Members...)
		evidence = append(evidence, page.Evidence)
	}
	return members, evidence, s.loadErr
}

func (s *registryChunkStore) CommitSync(ctx context.Context, snapshot Snapshot, members []Observation, source Source, revision int64, evidence ...MutationEvidence) (Snapshot, Source, error) {
	s.commits++
	return s.MemoryStore.CommitSync(ctx, snapshot, members, source, revision, evidence...)
}

const registryChunkEndpoint = "https://registry.example/ard/agents"
const registryChunkTenant = "00000000-0000-7000-8000-000000000001"
const registryChunkJob = "00000000-0000-7000-8000-000000000002"

func registryChunkSource(at time.Time) Source {
	return Source{ID: "00000000-0000-7000-8000-000000000003", TenantID: registryChunkTenant, Revision: 7, Type: SourceRegistry, RetrievalMode: RetrievalIndexed,
		ProfileID: ardProfileID, RegistryListURL: registryChunkEndpoint, PolicyID: "public", PolicyRevision: 1, PolicyDigest: federationTestPolicyDigest,
		Status: SourceError, LastError: "previous attempt", LastCompleteSnapshotID: "previous-snapshot", UpdatedAt: at}
}

func registryChunkContext(t *testing.T, source Source) context.Context {
	t.Helper()
	return registryChunkClaim(t, source, 1)
}

func registryChunkClaim(t *testing.T, source Source, attempt int) context.Context {
	t.Helper()
	ctx, err := identity.WithInternalJobAuthority(t.Context(), "source.sync", source.TenantID, source.ID, registryChunkJob, "worker", attempt,
		func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func TestRegistryChunkResumesAndCommitsOnlyCompleteInventory(t *testing.T) {
	t.Parallel()
	t.Run("normal handoff", func(t *testing.T) { testRegistryChunkResume(t, false) })
	t.Run("page retry and interrupted finalization", func(t *testing.T) { testRegistryChunkResume(t, true) })
}

func testRegistryChunkResume(t *testing.T, interrupt bool) {
	t.Helper()
	const pageCount = 9
	at := time.Date(2026, 9, 1, 11, 0, 0, 0, time.UTC)
	fakeClock := clock.NewFake(at)
	source := registryChunkSource(at)
	source.Scope = Scope{ExcludedIdentifiers: []string{"urn:air:registry.example:default:agent-2"}}
	sink := &recordingFederationEvidence{}
	store := &registryChunkStore{MemoryStore: NewMemoryStore(sink), retryDelay: 2 * time.Second}
	var pageDigests []string
	outbound := &automaticFetcher{fetch: func(request fetcher.Request, call int) (fetcher.Result, error) {
		// A refused request costs a reservation but does not advance the cursor.
		page := len(pageDigests) + 1
		expectedCursor := ""
		if page > 1 {
			expectedCursor = fmt.Sprintf("cursor-%d+/=", page-1)
		}
		parsed, err := url.Parse(request.URL)
		if err != nil || parsed.Query().Get("pageToken") != expectedCursor || parsed.Query().Get("pageSize") != "100" ||
			page > pageCount || store.reservations != call || store.current.Pages != page-1 || store.commits != 0 {
			t.Fatalf("fetch %d at %q, reservations %d, pages %d, commits %d", call, request.URL, store.reservations, store.current.Pages, store.commits)
		}
		if interrupt && call == pageCount {
			return fetcher.Result{Status: http.StatusTooManyRequests, RetryAfter: "1", FetchedAt: fakeClock.Now()}, nil
		}
		body := fmt.Sprintf(`{"items":[{"identifier":"urn:air:registry.example:default:agent-%d","displayName":"Agent","type":"application/a2a-agent-card+json","data":{"name":"Agent"}}],"total":%d`, page, pageCount)
		if page < pageCount {
			body += fmt.Sprintf(`,"pageToken":"cursor-%d+/="`, page)
		}
		body += "}"
		pageDigests = append(pageDigests, digestBytes([]byte(body)))
		return fetcher.Result{Status: http.StatusOK, MediaType: "application/json", Body: []byte(body), FetchedAt: at.Add(time.Duration(page) * time.Second)}, nil
	}}
	manager, err := NewManager(store, outbound, fakeClock, id.Generator{},
		WithResumableRegistryList(registryChunkEndpoint), WithEvidenceSink(sink, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSource(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	attempt := 0
	claim := func() (Snapshot, error) {
		attempt++
		ctx := identity.WithActor(registryChunkClaim(t, source, attempt), identity.Actor{
			TenantID: source.TenantID, Subject: audit.PrincipalIDCatalogWorker, ActorType: identity.ActorService,
		})
		ctx = audit.WithJobExecution(ctx, audit.JobExecution{ID: registryChunkJob, Kind: "source.sync", Trigger: "manual", Attempt: attempt})
		snapshot, err := manager.SyncAtRevision(ctx, source.ID, source.Revision)
		if err != nil {
			got, readErr := store.GetSource(ctx, source.TenantID, source.ID)
			if readErr != nil || got.LastCompleteSnapshotID != source.LastCompleteSnapshotID ||
				len(sink.audit) != 0 || len(sink.outbox) != 0 {
				t.Fatalf("claim %d changed the complete snapshot or wrote evidence before completion", attempt)
			}
		}
		return snapshot, err
	}
	snapshot, err := claim()
	var continuation *RegistryContinuationError
	if snapshot.ID != "" || !errors.As(err, &continuation) || continuation.Delay != time.Second || continuation.RetryScheduled ||
		len(outbound.requests) != 8 || len(store.pages) != 8 || store.current.Observed != 8 || store.current.NextToken != "cursor-8+/=" ||
		store.current.Terminal || store.commits != 0 || store.loads != 0 || store.deferrals != 0 || len(store.opened) != 1 {
		t.Fatalf("first chunk = %+v, %v, checkpoint %+v", snapshot, err, store.current)
	}
	initial := store.opened[0]
	fakeClock.Advance(continuation.Delay)
	wantRequests, wantLoads, wantDeferrals := pageCount, 1, 0
	wantCompleted := at.Add(pageCount * time.Second)
	if interrupt {
		wantRequests, wantLoads, wantDeferrals = pageCount+1, 2, 1
		snapshot, err = claim()
		if snapshot.ID != "" || !errors.As(err, &continuation) || !continuation.RetryScheduled || continuation.Delay != store.retryDelay ||
			store.deferrals != 1 || store.retryAfter != time.Second || !store.retryDeadline.Equal(initial.StartedAt.Add(registryRunAge)) ||
			store.current.Requests != pageCount || len(store.pages) != 8 ||
			store.current.NextToken != "cursor-8+/=" || store.current.Terminal || store.loads != 0 || store.commits != 0 {
			t.Fatalf("page retry = %+v, %v, checkpoint %+v", snapshot, err, store.current)
		}
		fakeClock.Advance(continuation.Delay)
		store.loadErr = catalog.E(catalog.CodeDependencyUnavailable, "temporary checkpoint read failure")
		snapshot, err = claim()
		class, _ := ClassifySyncError(err)
		if snapshot.ID != "" || !errors.Is(err, store.loadErr) || class != SyncFailureDependency || store.loads != 1 || store.commits != 0 ||
			!store.current.Terminal || store.current.NextToken != "" || len(store.pages) != pageCount ||
			store.reservations != wantRequests || len(outbound.requests) != wantRequests {
			t.Fatalf("interrupted finalization = %+v, %v, checkpoint %+v", snapshot, err, store.current)
		}
		// The next claim must finish from staging, even after the last page's fetch time.
		store.loadErr = nil
		fakeClock.Advance(10 * time.Second)
		wantCompleted = fakeClock.Now()
	}
	snapshot, err = claim()
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateRetainedSnapshotIntegrity(snapshot); err != nil {
		t.Fatalf("completed Registry inventory cannot be retained: %v", err)
	}
	if len(outbound.requests) != wantRequests || store.reservations != wantRequests || store.deferrals != wantDeferrals || len(store.pages) != pageCount ||
		store.loads != wantLoads || store.commits != 1 || len(store.opened) != attempt {
		t.Fatalf("fetches %d, reservations %d, deferrals %d, pages %d, loads %d, commits %d, opens %d", len(outbound.requests),
			store.reservations, store.deferrals, len(store.pages), store.loads, store.commits, len(store.opened))
	}
	for _, opened := range store.opened {
		if opened.BindingDigest != initial.BindingDigest {
			t.Fatal("resumed checkpoint lost its original binding")
		}
	}
	if snapshot.ID != initial.SnapshotID || !snapshot.StartedAt.Equal(at) ||
		!snapshot.RegistryCheckpointCommit || !snapshot.EnumerationComplete || !snapshot.ReconcileCurrentView ||
		snapshot.State != SnapshotComplete || snapshot.SourceRevision != source.Revision ||
		snapshot.BodyDigest != digestText("registry-list-snapshot-v1\x00"+strings.Join(pageDigests, "\x00")) ||
		len(snapshot.Retrievals) != pageCount || snapshot.MemberCount != pageCount-1 || !store.current.Terminal {
		t.Fatalf("unexpected completed snapshot %+v, checkpoint %+v", snapshot, store.current)
	}
	committed, err := store.GetSource(t.Context(), source.TenantID, source.ID)
	if err != nil || snapshot.CompletedAt == nil || !snapshot.CompletedAt.Equal(wantCompleted) ||
		committed.LastCompleteSnapshotID != snapshot.ID || committed.Status != SourceActive || committed.LastError != "" {
		t.Fatalf("completed inventory did not advance the source: %+v, %v", committed, err)
	}
	assertRegistryChunkEvidence(t, sink, snapshot.ID, attempt)
	for i, retrieval := range snapshot.Retrievals {
		if retrieval.RepresentationDigest != pageDigests[i] {
			t.Fatalf("retrieval %d has digest %q", i, retrieval.RepresentationDigest)
		}
	}
	wantMembers := make(map[string]bool)
	for page := 1; page <= pageCount; page++ {
		if page != 2 { // Source scope excludes the second entry.
			wantMembers[fmt.Sprintf("urn:air:registry.example:default:agent-%d", page)] = true
		}
	}
	members, overflow, err := store.ListCurrentObservations(t.Context(), source.TenantID, source.ID, len(wantMembers))
	if err != nil || overflow {
		t.Fatalf("current members: overflow=%t, err=%v", overflow, err)
	}
	for _, member := range members {
		bound, err := store.ObservationHasSnapshotEvidence(t.Context(), source.TenantID, member.ID, source.ID, snapshot.ID, source.Revision, member.ExactEntryDigest)
		if err != nil || !bound || !wantMembers[member.Identifier] {
			t.Fatalf("unexpected retained member: %s, bound=%t, err=%v", member.Identifier, bound, err)
		}
		delete(wantMembers, member.Identifier)
	}
	if len(wantMembers) != 0 {
		t.Fatalf("missing retained members: %v", wantMembers)
	}
}

func assertRegistryChunkEvidence(t *testing.T, sink *recordingFederationEvidence, snapshotID string, attempt int) {
	t.Helper()
	if len(sink.audit) != 1 || len(sink.outbox) != 1 {
		t.Fatalf("got %d audit and %d outbox records, want one each", len(sink.audit), len(sink.outbox))
	}
	record, event := sink.audit[0], sink.outbox[0]
	facts := auditFacts(t, record)
	if record.Action != audit.ActionSourceSyncCompleted || record.TargetID != snapshotID ||
		facts["jobId"] != registryChunkJob || facts["jobAttempt"] != json.Number(fmt.Sprint(attempt)) ||
		event.Type != events.CanonicalType("source.sync.completed") || event.Subject != snapshotID {
		t.Fatalf("incorrect completion evidence: %+v, %+v", record, event)
	}
	if err := events.ValidateReferenceData(event.Data, "source.sync.completed", "source_snapshot", snapshotID, record.AfterDigest, ""); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryChunkStopsOrDefersWithoutChangingCompleteSnapshot(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 1, 11, 0, 0, 0, time.UTC)
	rejected := errors.New("write refused")
	for _, tc := range []struct {
		name      string
		mutate    func(*registryChunkStore, *Source)
		status    int
		cancel    bool
		code      catalog.ErrorCode
		cause     error
		class     SyncFailureClass
		fetches   int
		deferrals int
		retry     time.Duration
	}{
		{name: "expired", mutate: func(s *registryChunkStore, _ *Source) { s.current.StartedAt = at.Add(-registryRunAge) }, code: catalog.CodeWorkLimitExceeded},
		{name: "page limit", mutate: func(s *registryChunkStore, _ *Source) { s.current.Pages = MaxResumableRegistryPages }, code: catalog.CodeWorkLimitExceeded},
		{name: "request limit", mutate: func(s *registryChunkStore, _ *Source) { s.current.Requests = MaxResumableRegistryRequests }, code: catalog.CodeWorkLimitExceeded},
		{name: "unapproved credential", mutate: func(_ *registryChunkStore, s *Source) { s.CredentialBinding = "binding" }, code: catalog.CodePreconditionFailed},
		{name: "open rejected", mutate: func(s *registryChunkStore, _ *Source) { s.openErr = rejected }, cause: rejected},
		{name: "reserve rejected", mutate: func(s *registryChunkStore, _ *Source) { s.reserveErr = rejected }, cause: rejected},
		{name: "save rejected", mutate: func(s *registryChunkStore, _ *Source) { s.saveErr = rejected }, fetches: 1, cause: rejected},
		{name: "permanent upstream rejection", status: http.StatusUnauthorized, fetches: 1, class: SyncFailureAuthentication},
		{name: "rate limited", status: http.StatusTooManyRequests, fetches: 1, deferrals: 1, retry: 19 * time.Second},
		{name: "budget spent", status: http.StatusServiceUnavailable, fetches: 1, deferrals: 1, code: catalog.CodeWorkLimitExceeded},
		{name: "retry write rejected", status: http.StatusServiceUnavailable, mutate: func(s *registryChunkStore, _ *Source) { s.deferErr = rejected }, fetches: 1, deferrals: 1, cause: rejected},
		{name: "cancelled while fetching", status: http.StatusServiceUnavailable, cancel: true, fetches: 1, class: SyncFailureCancelled},
		{name: "stored evidence missing", mutate: func(s *registryChunkStore, _ *Source) { s.current.Pages, s.current.Terminal = 1, true }, code: catalog.CodeDependencyUnavailable},
		{name: "stored evidence unreadable", mutate: func(s *registryChunkStore, _ *Source) {
			s.current.Pages, s.current.Terminal, s.loadErr = 1, true, rejected
		}, cause: rejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := registryChunkSource(at)
			store := &registryChunkStore{MemoryStore: NewMemoryStore(), current: RegistryCheckpoint{SnapshotID: "staged-snapshot", StartedAt: at}, retryDelay: tc.retry}
			if tc.mutate != nil {
				tc.mutate(store, &source)
			}
			ctx, cancel := context.WithCancel(registryChunkContext(t, source))
			defer cancel()
			outbound := &automaticFetcher{fetch: func(_ fetcher.Request, _ int) (fetcher.Result, error) {
				if tc.cancel {
					cancel()
				}
				status := tc.status
				if status == 0 {
					status = http.StatusOK
				}
				return fetcher.Result{Status: status, MediaType: "application/json", Body: []byte(`{"items":[],"total":0}`),
					RetryAfter: "19", FetchedAt: at}, nil
			}}
			manager, err := NewManager(store, outbound, clock.NewFake(at), id.Generator{})
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := manager.syncRegistryChunk(ctx, identity.Actor{TenantID: source.TenantID}, source)
			if err == nil || snapshot.ID != "" || store.commits != 0 || len(store.pages) != 0 ||
				len(outbound.requests) != tc.fetches || store.reservations != tc.fetches || store.deferrals != tc.deferrals {
				t.Fatalf("result = %+v, %v; requests %d, reservations %d, pages %d, deferrals %d, commits %d",
					snapshot, err, len(outbound.requests), store.reservations, len(store.pages), store.deferrals, store.commits)
			}
			class, _ := ClassifySyncError(err)
			if tc.code != "" && catalog.ErrorCodeOf(err) != tc.code || tc.cause != nil && !errors.Is(err, tc.cause) || tc.class != "" && class != tc.class {
				t.Fatalf("unexpected sync error %v (class %s)", err, class)
			}
			if tc.deferrals != 0 && (store.retryAfter != 19*time.Second || !store.retryDeadline.Equal(at.Add(registryRunAge))) {
				t.Fatalf("retry hint or wall-clock budget lost: %v, %v", store.retryAfter, store.retryDeadline)
			}
			if tc.retry != 0 {
				var continuation *RegistryContinuationError
				if !errors.As(err, &continuation) || continuation.Delay != tc.retry || !continuation.RetryScheduled {
					t.Fatalf("persisted retry = %v, want scheduled continuation after %v", err, tc.retry)
				}
			}
		})
	}
}

func TestResumableRegistryEndpointSelection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		endpoint string
		valid    bool
	}{
		{endpoint: "", valid: true},
		{endpoint: registryChunkEndpoint, valid: true},
		{endpoint: "http://registry.example/ard/agents"},
		{endpoint: "https://registry.example/ard/agents/"},
		{endpoint: "https://registry.example/ard/agents?"},
		{endpoint: "https://registry.example/ard/agents?pageSize=100"},
		{endpoint: "https://registry.example/ard/agents#fragment"},
		{endpoint: "https://user@registry.example/ard/agents"},
		{endpoint: "https://registry.example/%zz"},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			manager, err := NewManager(NewMemoryStore(), &automaticFetcher{}, clock.NewFake(time.Now()), id.Generator{}, WithResumableRegistryList(tc.endpoint))
			if (err == nil) != tc.valid {
				t.Fatalf("selected endpoint %q: %v", tc.endpoint, err)
			}
			if tc.valid && manager.resumableRegistryList != tc.endpoint {
				t.Fatalf("selected endpoint = %q", manager.resumableRegistryList)
			}
		})
	}
}

func TestRegistryChunkRequiresMatchingLeaseAndDurableStore(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 1, 11, 0, 0, 0, time.UTC)
	source := registryChunkSource(at)
	outbound := &automaticFetcher{fetch: func(fetcher.Request, int) (fetcher.Result, error) {
		t.Fatal("unadmitted Registry request")
		return fetcher.Result{}, nil
	}}
	memory := NewMemoryStore()
	store := &registryChunkStore{MemoryStore: memory}
	manager, err := NewManager(store, outbound, clock.NewFake(at), id.Generator{})
	if err != nil {
		t.Fatal(err)
	}
	foreign := source
	foreign.ID = "00000000-0000-7000-8000-000000000004"
	for _, tc := range []struct {
		name      string
		unclaimed bool
		source    Source
		store     Store
		want      catalog.ErrorCode
	}{
		{name: "no Job claim", unclaimed: true, source: source, store: store, want: catalog.CodeForbidden},
		{name: "wrong source", source: foreign, store: store, want: catalog.CodeForbidden},
		{name: "no durable checkpoints", source: source, store: memory, want: catalog.CodePreconditionFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager.store = tc.store
			callContext := t.Context()
			if !tc.unclaimed {
				callContext = registryChunkContext(t, source)
			}
			result, err := manager.syncRegistryChunk(callContext, identity.Actor{TenantID: source.TenantID}, tc.source)
			if result.ID != "" || catalog.ErrorCodeOf(err) != tc.want || len(store.opened) != 0 {
				t.Fatalf("unadmitted chunk = %+v, %v; opens %d", result, err, len(store.opened))
			}
		})
	}
}

func TestRegistrySyncRefusesChangedSelectionWithRetainedCheckpoint(t *testing.T) {
	t.Parallel()
	unavailable := catalog.E(catalog.CodeDependencyUnavailable, "checkpoint lookup unavailable")
	for _, tc := range []struct {
		name, endpoint string
		lookupErr      error
		code           catalog.ErrorCode
	}{
		{name: "disabled selection", code: catalog.CodePreconditionFailed},
		{name: "changed selection", endpoint: "https://other.example/ard/agents", code: catalog.CodePreconditionFailed},
		{name: "checkpoint unavailable", lookupErr: unavailable, code: catalog.CodeDependencyUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Date(2026, 9, 1, 11, 0, 0, 0, time.UTC)
			source := registryChunkSource(at)
			store := &registryChunkStore{MemoryStore: NewMemoryStore(), current: RegistryCheckpoint{SnapshotID: "retained"}, checkpointErr: tc.lookupErr}
			if _, err := store.CreateSource(t.Context(), source); err != nil {
				t.Fatal(err)
			}
			manager, err := NewManager(store, &automaticFetcher{fetch: func(fetcher.Request, int) (fetcher.Result, error) {
				t.Fatal("saved checkpoint fell back to ordinary enumeration")
				return fetcher.Result{}, nil
			}}, clock.NewFake(at), id.Generator{}, WithResumableRegistryList(tc.endpoint))
			if err != nil {
				t.Fatal(err)
			}
			ctx := identity.WithActor(registryChunkContext(t, source), identity.Actor{
				TenantID: source.TenantID, Subject: audit.PrincipalIDCatalogWorker, ActorType: identity.ActorService,
			})
			result, err := manager.SyncAtRevision(ctx, source.ID, source.Revision)
			if result.ID != "" || catalog.ErrorCodeOf(err) != tc.code || tc.lookupErr != nil && !errors.Is(err, tc.lookupErr) || len(store.opened) != 0 || store.commits != 0 {
				t.Fatalf("changed selection = %+v, %v; opens %d, commits %d", result, err, len(store.opened), store.commits)
			}
		})
	}
}

type registryFinalizationFetcher struct {
	*automaticFetcher
	credentialErr, policyErr error
	checked                  []Source
}

func (f *registryFinalizationFetcher) ValidateRegistryCredential(_ context.Context, source Source) error {
	f.checked = append(f.checked, source)
	return f.credentialErr
}

func (f *registryFinalizationFetcher) EgressPolicy() EgressPolicy {
	return EgressPolicy{Digest: f.PolicyDigest()}
}

func (f *registryFinalizationFetcher) FinalizeEgress(_ context.Context, digest string, complete func() error) error {
	if digest != f.PolicyDigest() {
		return errors.New("finalization lost policy binding")
	}
	if f.policyErr != nil {
		return f.policyErr
	}
	return complete()
}

func TestRegistryFinalizationFencesCurrentEgressAndCredential(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 1, 11, 0, 0, 0, time.UTC)
	policyChanged := catalog.E(catalog.CodePreconditionFailed, "policy changed")
	for _, tc := range []struct {
		name        string
		policyErr   error
		credErr     error
		checks      int
		commits     int
		expire      bool
		noValidator bool
		code        catalog.ErrorCode
	}{
		{name: "current approval", checks: 1, commits: 1},
		{name: "policy replaced", policyErr: policyChanged, code: catalog.CodePreconditionFailed},
		{name: "credential replaced", credErr: fetcher.ErrCredentialChanged, checks: 1, code: catalog.CodePreconditionFailed},
		{name: "validator absent", noValidator: true, code: catalog.CodeInternal},
		{name: "deadline elapsed at finalization", expire: true, code: catalog.CodeWorkLimitExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := registryChunkSource(at)
			source.CredentialBinding, source.CredentialRevision = "owned-binding", "approved-revision"
			checkpoint := RegistryCheckpoint{SnapshotID: "retained", StartedAt: at, Pages: 1, Requests: 1, Terminal: true}
			endpointDigest := digestText(source.RegistryListURL)
			store := &registryChunkStore{MemoryStore: NewMemoryStore(), current: checkpoint, pages: []RegistryCheckpointPage{{
				Number: 1, Evidence: RetrievalEvidence{ID: "page-evidence", FetchedAt: at, ProfileID: source.ProfileID,
					RequestKey: digestText("page-request"), RequestedURLDigest: endpointDigest, FinalURLDigest: endpointDigest,
					Status: http.StatusOK, ReceivedBody: true, RepresentationDigest: digestText(`{"items":[],"total":0}`)},
			}}}
			if _, err := store.CreateSource(t.Context(), source); err != nil {
				t.Fatal(err)
			}
			outbound := &registryFinalizationFetcher{automaticFetcher: &automaticFetcher{}, credentialErr: tc.credErr, policyErr: tc.policyErr}
			var transport Fetcher = outbound
			if tc.noValidator {
				transport = outbound.automaticFetcher
			}
			currentTime := at
			if tc.expire {
				currentTime = at.Add(registryRunAge)
			}
			manager, err := NewManager(store, transport, clock.NewFake(currentTime), id.Generator{})
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := manager.completeRegistryCheckpoint(registryChunkContext(t, source), identity.Actor{TenantID: source.TenantID}, source, store, checkpoint)
			if tc.code != "" {
				if catalog.ErrorCodeOf(err) != tc.code {
					t.Fatalf("rejected finalization = %+v, %v, want %s", snapshot, err, tc.code)
				}
			} else if err != nil || snapshot.ID != checkpoint.SnapshotID {
				t.Fatalf("current authority = %+v, %v", snapshot, err)
			}
			if len(outbound.checked) != tc.checks || store.commits != tc.commits {
				t.Fatalf("credential checks %d, commits %d", len(outbound.checked), store.commits)
			}
			if tc.checks == 1 {
				got := outbound.checked[0]
				if got.ID != source.ID || got.TenantID != source.TenantID || got.CredentialBinding != source.CredentialBinding ||
					got.CredentialRevision != source.CredentialRevision || got.RegistryListURL != source.RegistryListURL {
					t.Fatalf("credential validation lost admitted source binding: %+v", got)
				}
			}
		})
	}
}

type cancellingRegistryEvidenceID struct{ cancel context.CancelFunc }

func (g cancellingRegistryEvidenceID) New(at time.Time) (string, error) {
	g.cancel()
	return (id.Generator{}).New(at)
}

func TestRegistryCheckpointPageFailsClosedBeforeStaging(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 1, 11, 0, 0, 0, time.UTC)
	const entry = `"identifier":"urn:air:registry.example:default:one","displayName":"One","type":"application/a2a-agent-card+json","data":{"name":"One"}`
	const validPage = `{"items":[{` + entry + `}],"total":1}`
	idsUnavailable := errors.New("identifier allocation failed")
	for _, tc := range []struct {
		name, body string
		cursor     string
		observed   int
		idsFailAt  int
		cancel     bool
		code       catalog.ErrorCode
		cause      error
		calls      int
	}{
		{name: "corrupt saved cursor", cursor: "private-token\n", code: catalog.CodeInvalidArgument},
		{name: "advertised inventory beyond ceiling", body: fmt.Sprintf(`{"items":[],"total":%d,"pageToken":"more"}`, MaxResumableRegistryMembers+1),
			code: catalog.CodeWorkLimitExceeded, calls: 1},
		{name: "observed inventory beyond ceiling without total", observed: MaxResumableRegistryMembers, body: `{"items":[{` + entry + `}]}`,
			code: catalog.CodeWorkLimitExceeded, calls: 1},
		{name: "at observed inventory ceiling", observed: MaxResumableRegistryMembers - 1, body: `{"items":[{` + entry + `}]}`, calls: 1},
		{name: "entry requires a second request", body: `{"items":[{"@context":"https://contexts.example/required.jsonld",` + entry + `}],"total":1}`,
			code: catalog.CodeInvalidArgument, calls: 1},
		{name: "cancelled after page received", body: validPage, cancel: true, cause: context.Canceled, calls: 1},
		{name: "missing retrieval evidence", body: `{"items":[],"total":0}`, idsFailAt: 1, code: catalog.CodeDependencyUnavailable, calls: 1},
		{name: "observation identity failure", body: validPage, idsFailAt: 2, cause: idsUnavailable, calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			outbound := &automaticFetcher{fetch: func(request fetcher.Request, call int) (fetcher.Result, error) {
				if call != 1 || !strings.HasPrefix(request.URL, registryChunkEndpoint+"?") {
					t.Fatalf("unexpected Registry request #%d to %q", call, request.URL)
				}
				return fetcher.Result{Status: http.StatusOK, MediaType: "application/json", Body: []byte(tc.body), FetchedAt: at}, nil
			}}
			var ids IDGenerator = &administrationIDs{failAt: tc.idsFailAt, err: idsUnavailable}
			if tc.cancel {
				ids = cancellingRegistryEvidenceID{cancel: cancel}
			}
			manager, err := NewManager(NewMemoryStore(), outbound, clock.NewFake(at), ids)
			if err != nil {
				t.Fatal(err)
			}
			source := registryChunkSource(at)
			checkpoint := RegistryCheckpoint{SnapshotID: "staged-snapshot", StartedAt: at, Observed: tc.observed, NextToken: tc.cursor}
			page, err := manager.readRegistryCheckpointPage(ctx, source, checkpoint)
			if len(outbound.requests) != tc.calls {
				t.Fatalf("made %d requests, want %d", len(outbound.requests), tc.calls)
			}
			if tc.code == "" && tc.cause == nil {
				if err != nil || len(page.Members) != 1 || page.Evidence.ID == "" {
					t.Fatalf("valid page rejected: %+v, %v", page, err)
				}
				return
			}
			if err == nil || tc.code != "" && catalog.ErrorCodeOf(err) != tc.code || tc.cause != nil && !errors.Is(err, tc.cause) ||
				len(page.Members) != 0 || page.Evidence.ID != "" {
				t.Fatalf("invalid page yielded usable evidence or wrong error: %+v, %v", page, err)
			}
			if tc.cursor != "" && strings.Contains(err.Error(), "private-token") {
				t.Fatal("invalid cursor leaked into the returned error")
			}
		})
	}
}

func TestRegistryChunkRequiresSnapshotIdentityAndCompletionAudit(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 1, 11, 0, 0, 0, time.UTC)
	source := registryChunkSource(at)
	ctx := registryChunkContext(t, source)
	actor := identity.Actor{TenantID: source.TenantID}
	outbound := &automaticFetcher{fetch: func(fetcher.Request, int) (fetcher.Result, error) {
		t.Fatal("unexpected outbound request")
		return fetcher.Result{}, nil
	}}
	unavailable := errors.New("snapshot identity unavailable")
	store := &registryChunkStore{MemoryStore: NewMemoryStore()}
	manager, err := NewManager(store, outbound, clock.NewFake(at), failingMaintenanceIDGenerator{err: unavailable})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := manager.syncRegistryChunk(ctx, actor, source)
	if snapshot.ID != "" || !errors.Is(err, unavailable) || len(store.opened) != 0 {
		t.Fatalf("identity failure resulted in checkpoint creation: %+v, %v, opens %d", snapshot, err, len(store.opened))
	}

	store.current = RegistryCheckpoint{SnapshotID: "retained", StartedAt: at, Pages: 1, Terminal: true}
	store.pages = []RegistryCheckpointPage{{Evidence: RetrievalEvidence{ID: "retained-page", FetchedAt: at}}}
	manager, err = NewManager(store, outbound, clock.NewFake(at), id.Generator{}, WithEvidenceSink(&recordingFederationEvidence{}, false))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err = manager.syncRegistryChunk(ctx, actor, source)
	if snapshot.ID != "" || catalog.ErrorCodeOf(err) != catalog.CodeInternal || store.commits != 0 {
		t.Fatalf("missing audit execution yielded completion: %+v, %v; commits %d", snapshot, err, store.commits)
	}
}

func TestRegistryContinuationErrorDoesNotDiscloseCheckpointState(t *testing.T) {
	continuation := &RegistryContinuationError{Delay: 11 * time.Second, RetryScheduled: true}
	wrapped := fmt.Errorf("source sync: %w", continuation)
	var got *RegistryContinuationError
	if !errors.As(wrapped, &got) || got != continuation ||
		wrapped.Error() != "source sync: registry synchronization has a saved continuation" {
		t.Fatalf("unexpected continuation signal: %v", wrapped)
	}
}
