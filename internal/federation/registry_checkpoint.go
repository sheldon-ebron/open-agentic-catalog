package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/fetcher"
)

const (
	MaxResumableRegistryPages      = 128
	MaxResumableRegistryMembers    = MaxResumableRegistryPages * registryListPageSize
	MaxResumableRegistryRequests   = 192
	MaxRegistryStagedBytes         = 64 << 20
	MaxRegistryConsecutiveFailures = 5
	registryChunkPages             = 8
	registryPageBytes              = 512 << 10
	registryRunAge                 = 30 * time.Minute
	registryFinalizationDuration   = time.Minute
)

// RegistryCheckpoint is private state of one claimed synchronization. The
// continuation is opaque and must never be included in API or audit results.
type RegistryCheckpoint struct {
	SnapshotID    string
	BindingDigest string
	StartedAt     time.Time
	NextToken     string
	Pages         int
	Requests      int
	Observed      int
	ExpectedTotal *int
	Terminal      bool
}

// RegistryCheckpointPage carries one parsed List response and its duplicate
// keys. Members contains only in-scope, fully normalized observations.
type RegistryCheckpointPage struct {
	Number            int
	NextToken         string
	Observed          int
	ExpectedTotal     *int
	ExactDigests      []string
	CanonicalDigests  []string
	NormalizedDigests []string
	Evidence          RetrievalEvidence
	Members           []Observation
}

// RegistryCheckpointStore is used only by the explicitly selected PostgreSQL
// worker path. Each write must fence the current source revision and Job lease.
type RegistryCheckpointStore interface {
	HasRegistryCheckpoint(context.Context, Source) (bool, error)
	OpenRegistryCheckpoint(context.Context, Source, RegistryCheckpoint) (RegistryCheckpoint, error)
	ReserveRegistryRequest(context.Context, Source, RegistryCheckpoint) error
	SaveRegistryPage(context.Context, Source, RegistryCheckpoint, RegistryCheckpointPage) error
	DeferRegistryRequest(ctx context.Context, source Source, checkpoint RegistryCheckpoint, now, deadline time.Time, retryAfter time.Duration) (time.Duration, error)
	LoadRegistrySnapshot(context.Context, Source, RegistryCheckpoint) ([]Observation, []RetrievalEvidence, error)
}

// RegistryContinuationError releases the current worker slot until the next chunk
// is due. It is scheduling progress, not successful job completion.
type RegistryContinuationError struct {
	Delay          time.Duration
	RetryScheduled bool
}

func (*RegistryContinuationError) Error() string {
	return "registry synchronization has a saved continuation"
}

// ValidResumableRegistryURL admits an exact HTTPS List endpoint without a
// query. Source approval remains responsible for egress and endpoint discovery.
func ValidResumableRegistryURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && catalog.ValidExternalHTTPSURL(value) && u.RawQuery == "" && !u.ForceQuery && strings.HasSuffix(u.Path, "/agents")
}

func WithResumableRegistryList(endpoint string) ManagerOption {
	return func(m *Manager) error {
		if endpoint != "" && !ValidResumableRegistryURL(endpoint) {
			return errors.New("resumable Registry List requires an exact HTTPS /agents endpoint")
		}
		m.resumableRegistryList = endpoint
		return nil
	}
}

// Management must still accept current Registry membership after a selected
// endpoint has been disabled or changed.
func (m *Manager) currentMembershipLimit(source Source) int {
	if source.Type == SourceRegistry {
		return MaxResumableRegistryMembers
	}
	return m.maxEntries
}

func (m *Manager) syncRegistryChunk(ctx context.Context, actor identity.Actor, source Source) (Snapshot, error) {
	store, ok := m.store.(RegistryCheckpointStore)
	if !ok {
		return Snapshot{}, catalog.E(catalog.CodePreconditionFailed, "resumable Registry List requires durable PostgreSQL checkpoints")
	}
	lease, ok := identity.InternalLeaseFrom(ctx)
	if !ok || lease.Kind != "source.sync" || lease.TenantID != source.TenantID || lease.Target != source.ID {
		return Snapshot{}, catalog.E(catalog.CodeForbidden, "resumable Registry List requires a claimed synchronization Job")
	}
	if source.CredentialBinding != "" && source.CredentialRevision == "" {
		return Snapshot{}, catalog.E(catalog.CodePreconditionFailed, "resumable Registry List requires an approved credential revision")
	}
	now := catalog.TransitionTime(m.clock.Now(), source.UpdatedAt)
	snapshotID, err := m.ids.New(now)
	if err != nil {
		return Snapshot{}, err
	}
	// The revision includes scope, origin and credential binding. Bind the
	// effective policy and credential revision as well before sending any page.
	binding, err := json.Marshal([]any{source.ID, source.Revision, source.RegistryListURL, source.ProfileID, source.Scope, source.PolicyDigest, source.CredentialBinding, source.CredentialRevision})
	if err != nil {
		return Snapshot{}, err
	}
	checkpoint, err := store.OpenRegistryCheckpoint(ctx, source, RegistryCheckpoint{
		SnapshotID: snapshotID, BindingDigest: digestBytes(binding), StartedAt: now,
	})
	if err != nil {
		return Snapshot{}, err
	}
	deadline := checkpoint.StartedAt.Add(registryRunAge)
	remaining := deadline.Sub(m.clock.Now())
	if remaining <= 0 {
		return Snapshot{}, catalog.E(catalog.CodeWorkLimitExceeded, "Registry synchronization expired before the inventory was complete")
	}
	chunkCtx, cancel := context.WithTimeout(ctx, min(maxSyncDuration, remaining))
	defer cancel()
	for i := 0; i < registryChunkPages && !checkpoint.Terminal; i++ {
		if checkpoint.Pages >= MaxResumableRegistryPages || checkpoint.Requests >= MaxResumableRegistryRequests {
			return Snapshot{}, catalog.E(catalog.CodeWorkLimitExceeded, "Registry synchronization exceeded the selected page or request limit")
		}
		if err := store.ReserveRegistryRequest(chunkCtx, source, checkpoint); err != nil {
			return Snapshot{}, err
		}
		checkpoint.Requests++
		page, err := m.readRegistryCheckpointPage(chunkCtx, source, checkpoint)
		if err != nil {
			class, after := ClassifySyncError(err)
			if ctx.Err() == nil && (class == SyncFailureRateLimited || class == SyncFailureTransient || class == SyncFailureDependency) {
				delay, persistErr := store.DeferRegistryRequest(ctx, source, checkpoint, m.clock.Now(), deadline, after)
				if persistErr != nil {
					return Snapshot{}, persistErr
				}
				if delay > 0 {
					return Snapshot{}, &RegistryContinuationError{Delay: delay, RetryScheduled: true}
				}
				return Snapshot{}, catalog.E(catalog.CodeWorkLimitExceeded, "Registry synchronization exhausted its retry budget")
			}
			return Snapshot{}, err
		}
		if err := m.finalizeEgress(chunkCtx, source.PolicyDigest, func() error {
			return store.SaveRegistryPage(chunkCtx, source, checkpoint, page)
		}); err != nil {
			return Snapshot{}, err
		}
		checkpoint.Pages++
		checkpoint.Observed += page.Observed
		checkpoint.ExpectedTotal = page.ExpectedTotal
		checkpoint.NextToken = page.NextToken
		checkpoint.Terminal = page.NextToken == ""
	}
	if !checkpoint.Terminal {
		return Snapshot{}, &RegistryContinuationError{Delay: time.Second}
	}
	return m.completeRegistryCheckpoint(ctx, actor, source, store, checkpoint)
}

func (m *Manager) readRegistryCheckpointPage(ctx context.Context, source Source, checkpoint RegistryCheckpoint) (RegistryCheckpointPage, error) {
	page := RegistryCheckpointPage{Number: checkpoint.Pages + 1, ExpectedTotal: checkpoint.ExpectedTotal}
	pageURL, err := appendRegistryPageToken(source.RegistryListURL, checkpoint.NextToken)
	if err != nil {
		return page, catalog.E(catalog.CodeInvalidArgument, "invalid saved Registry List continuation")
	}
	access := accessForSource(source, true)
	*access.credentialRevision = source.CredentialRevision
	// This profile uses pinned/offline contexts. A List page is the only
	// allowed request, including requests attempted by the JSON-LD parser.
	run := newSyncRun(source)
	run.requestLimit = 1
	ctx = context.WithValue(ctx, syncRunContextKey{}, run)
	request := fetcher.Request{Accept: []string{"application/json"}, RejectRedirects: true, RejectOriginChanges: true,
		ExpectedCredentialRevision: source.CredentialRevision, MaxResponseBytes: registryPageBytes, RedactQueryInErrors: true}
	result, accept, err := m.fetchForParsing(ctx, access, pageURL, source.ProfileID, request, false, false)
	if err != nil {
		if errors.Is(err, fetcher.ErrCredentialChanged) || errors.Is(err, fetcher.ErrPolicyDenied) {
			return page, catalog.Wrap(catalog.CodeSourcePolicyDenied, "Registry List egress or credential approval is no longer valid", err)
		}
		if errors.Is(err, fetcher.ErrResponseTooLarge) {
			return page, catalog.Wrap(catalog.CodeWorkLimitExceeded, "Registry List response exceeds its decoded byte limit", err)
		}
		return page, err
	}
	if result.FinalURL != pageURL {
		return page, catalog.E(catalog.CodePreconditionFailed, "Registry List endpoint changed during synchronization")
	}
	if result.Status != http.StatusOK || !jsonResponseMediaType(result.MediaType) {
		return page, syncHTTPError(result)
	}
	wire, err := decodeRegistryListPage(result.Body, registryListPageSize)
	if err != nil {
		return page, catalog.E(catalog.CodeInvalidArgument, "Registry List returned an invalid page")
	}
	page.NextToken, page.Observed = wire.PageToken, len(wire.Items)
	observed := checkpoint.Observed + page.Observed
	if wire.Total != nil {
		if page.ExpectedTotal != nil && *page.ExpectedTotal != *wire.Total {
			return page, catalog.E(catalog.CodeInvalidArgument, "Registry List total changed during synchronization")
		}
		page.ExpectedTotal = wire.Total
	}
	if observed > MaxResumableRegistryMembers || page.ExpectedTotal != nil && *page.ExpectedTotal > MaxResumableRegistryMembers {
		return page, catalog.E(catalog.CodeWorkLimitExceeded, "Registry List exceeds the selected membership limit")
	}
	if page.ExpectedTotal != nil && (observed > *page.ExpectedTotal || wire.TokenPresent == (observed == *page.ExpectedTotal)) {
		return page, catalog.E(catalog.CodeInvalidArgument, "Registry List membership and continuation disagree")
	}
	for index, raw := range wire.Items {
		if err := ctx.Err(); err != nil {
			return page, err
		}
		template, err := json.Marshal(map[string]any{"entries": []json.RawMessage{raw}})
		if err != nil {
			return page, err
		}
		document, err := m.parseDocumentWithAccess(ctx, template, "application/ard+json", access)
		if err != nil || len(document.entries) != 1 || run.partial || access.operationError() != nil {
			return page, catalog.E(catalog.CodeInvalidArgument, "Registry List entry could not be retained under the selected profile")
		}
		entry := document.entries[0]
		page.ExactDigests = append(page.ExactDigests, digestBytes(raw))
		if canonical, valid := normalizeJSONValue(raw); valid {
			page.CanonicalDigests = append(page.CanonicalDigests, digestBytes(canonical))
		}
		if normalized := normalizedSourceEntryDigest(entry, source.ProfileID); normalized != "" {
			page.NormalizedDigests = append(page.NormalizedDigests, normalized)
		}
		if !scopeMatches(source.Scope, entry) {
			continue
		}
		entry.RetrievalDigest = result.BodyDigest
		entry.EntryLocation = "/items/" + strconv.Itoa(index)
		observedAt := catalog.TransitionTime(result.FetchedAt, checkpoint.StartedAt)
		observation, err := m.observation(source.TenantID, source, checkpoint.SnapshotID, entry, index, observedAt)
		if err != nil {
			return page, err
		}
		page.Members = append(page.Members, observation)
	}
	accept(false)
	if len(run.retrievals) != 1 || run.retrievals[0].RepresentationDigest != result.BodyDigest {
		return page, catalog.E(catalog.CodeDependencyUnavailable, "Registry List page lacks retrieval evidence")
	}
	page.Evidence = run.retrievals[0]
	page.Evidence.FetchedAt = catalog.TransitionTime(page.Evidence.FetchedAt, checkpoint.StartedAt)
	return page, nil
}

func (m *Manager) completeRegistryCheckpoint(ctx context.Context, actor identity.Actor, source Source, store RegistryCheckpointStore, checkpoint RegistryCheckpoint) (Snapshot, error) {
	remaining := checkpoint.StartedAt.Add(registryRunAge).Sub(m.clock.Now())
	if remaining <= 0 {
		return Snapshot{}, catalog.E(catalog.CodeWorkLimitExceeded, "Registry synchronization expired before the inventory was committed")
	}
	ctx, cancel := context.WithTimeout(ctx, min(registryFinalizationDuration, remaining))
	defer cancel()
	members, retrievals, err := store.LoadRegistrySnapshot(ctx, source, checkpoint)
	if err != nil {
		return Snapshot{}, err
	}
	if len(retrievals) != checkpoint.Pages || len(members) > checkpoint.Observed {
		return Snapshot{}, catalog.E(catalog.CodeDependencyUnavailable, "Registry checkpoint membership or page evidence is incomplete")
	}
	completed := catalog.TransitionTime(m.clock.Now(), checkpoint.StartedAt)
	digests := make([]string, 0, len(retrievals))
	for _, retrieval := range retrievals {
		completed = catalog.TransitionTime(completed, retrieval.FetchedAt)
		digests = append(digests, retrieval.RepresentationDigest)
	}
	snapshot := Snapshot{ID: checkpoint.SnapshotID, TenantID: source.TenantID, SourceID: source.ID, SourceRevision: source.Revision,
		State: SnapshotComplete, EnumerationComplete: true, ReconcileCurrentView: true, StartedAt: checkpoint.StartedAt,
		CompletedAt: &completed, PolicyID: source.PolicyID, PolicyRevision: source.PolicyRevision, PolicyDigest: source.PolicyDigest,
		CredentialRevision: source.CredentialRevision, MemberCount: len(members), BodyDigest: digestListPages(digests), Retrievals: retrievals,
		RegistryCheckpointCommit: true}
	source.LastCompleteSnapshotID = snapshot.ID
	source.LastSyncAt, source.UpdatedAt, source.Status, source.LastError = &completed, completed, SourceActive, ""
	evidence, err := m.syncEvidence(ctx, actor, source, snapshot, "")
	if err != nil {
		return Snapshot{}, err
	}
	err = m.finalizeEgress(ctx, source.PolicyDigest, func() error {
		if source.CredentialBinding != "" {
			validator, ok := m.fetcher.(interface {
				ValidateRegistryCredential(context.Context, Source) error
			})
			if !ok {
				return catalog.E(catalog.CodeInternal, "Registry credential validation is unavailable")
			}
			if err := validator.ValidateRegistryCredential(ctx, source); err != nil {
				return catalog.Wrap(catalog.CodePreconditionFailed, "Registry credential changed before finalization", err)
			}
		}
		snapshot, _, err = m.store.CommitSync(ctx, snapshot, members, source, source.Revision, evidence)
		return err
	})
	return snapshot, err
}
