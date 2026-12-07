package catalog

import (
	"encoding/json"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/identityfixture"
)

func TestMyWorkExactAttributionQueuesAndRetainedReleases(t *testing.T) {
	f, _, _, direct, grouped := collectionFixture(t)
	actor, _ := identity.FromContext(direct)
	own := workOwner{actor.TenantID, actor.MembershipID, actor.RealmID}
	f.repo.workOwners = map[string]workOwner{}
	// Exact immutable submission attribution; CreatedBy/SubmittedBy alone never grant ownership.
	for _, submission := range f.repo.submissions {
		submission.State = SubmissionApproved
		l := f.repo.listings[submission.ListingID]
		for _, revision := range f.repo.listingRevisions {
			if revision.ListingID == l.ID {
				l.CandidateRevisionID = revision.ID
				submission.ListingRevisionID = revision.ID
				submission.VersionRevisionID = revision.VersionRevisionID
			}
		}
		f.repo.listings[l.ID] = l
		f.repo.submissions[submission.ID] = submission
		f.repo.workOwners[workAttributionKey("review_submission", submission.ID, "")] = own
	}
	// Existing fixture releases refer to its template submission, so only the
	// deliberately bound exact retained release below must exclude a row.
	rows, err := f.service.ListPersonalWork(direct, PersonalWorkRequest{Queue: "approved", Limit: 1})
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	next, err := f.service.ListPersonalWork(direct, PersonalWorkRequest{Queue: "approved", AfterID: rows[0].ID, Limit: 1})
	if err != nil || len(next) != 1 || next[0].ID != rows[1].ID {
		t.Fatal(next, err)
	}
	if got, e := f.service.ListPersonalWork(grouped, PersonalWorkRequest{Queue: "approved", Limit: 1}); e != nil || len(got) != 0 {
		t.Fatal("other caller attributed", got, e)
	}
	id := rows[0].SubmissionID
	s := f.repo.submissions[id]
	l := f.repo.listings[s.ListingID]
	l.CandidateRevisionID = "newer-candidate"
	f.repo.listings[l.ID] = l
	rows, err = f.service.ListPersonalWork(direct, PersonalWorkRequest{Queue: "approved", Limit: 100})
	if err != nil || len(rows) != 2 {
		t.Fatal("new candidate revoked approval", rows, err)
	}
	for _, state := range []ReleaseState{ReleasePublished, ReleaseDeprecated, ReleaseRetired, ReleaseSuperseded, ReleaseRevoked} {
		f.repo.releases["retained-release"] = ListingRelease{ID: "retained-release", TenantID: actor.TenantID, SubmissionID: id, State: state}
		got, e := f.service.ListPersonalWork(direct, PersonalWorkRequest{Queue: "approved", Limit: 100})
		if e != nil || len(got) != 1 {
			t.Fatal("retained release not excluded", state, got, e)
		}
	}
	delete(f.repo.releases, "retained-release")
	s.State = SubmissionChangesRequired
	f.repo.submissions[id] = s
	changed, e := f.service.ListPersonalWork(direct, PersonalWorkRequest{Queue: "changes_required", Limit: 100})
	if e != nil || len(changed) != 1 || changed[0].CurrentCandidateRevisionID != "newer-candidate" || changed[0].ListingRevisionID != s.ListingRevisionID {
		t.Fatal(changed, e)
	}
	later := s
	later.ID = "later-submission"
	later.State = SubmissionSubmitted
	later.SubmittedAt = later.SubmittedAt.Add(1)
	f.repo.submissions[later.ID] = later
	if got, e := f.service.ListPersonalWork(direct, PersonalWorkRequest{Queue: "changes_required", Limit: 100}); e != nil || len(got) != 0 {
		t.Fatal("resubmitted correction still pending", got, e)
	}
	// A same-subject attribution in another realm is never guessed into this queue.
	f.repo.workOwners[workAttributionKey("review_submission", later.ID, "")] = workOwner{own.Tenant, own.Member, collectionHiddenNamespace}
	if got, e := f.service.ListPersonalWork(direct, PersonalWorkRequest{Queue: "submitted", Limit: 100}); e != nil || len(got) != 0 {
		t.Fatal("realm escaped", got, e)
	}
}

func TestMyWorkMovesExactSubmittedCandidateOutOfDrafts(t *testing.T) {
	fixture := newGuardrailFixture(t)
	service := fixture.service
	ctx := fixture.adminContext()
	namespace, err := service.CreateNamespace(ctx, CreateNamespaceInput{Slug: "review", DisplayName: "Review"})
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := service.CreatePublisher(ctx, CreatePublisherInput{DisplayName: "Example Publisher", Domains: []string{"catalog.example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	createVersion := func(name string) (Resource, VersionRevision) {
		t.Helper()
		resource, err := service.CreateResource(ctx, CreateResourceInput{
			NamespaceID: namespace.ID, CanonicalIdentifier: "urn:air:catalog.example.com:review:" + name, Kind: KindAgent,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, revision, _, err := service.CreateVersion(ctx, resource.ID, CreateVersionInput{
			Version: "1.0", Representations: []RepresentationInput{{Role: RepresentationPrimary, MediaType: "application/json", Data: json.RawMessage(`{"name":"Example"}`)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return resource, revision
	}
	resource, version := createVersion("listing")
	_, unrelated := createVersion("unrelated-draft")
	listing, err := service.CreateListing(ctx, CreateListingInput{NamespaceID: namespace.ID, ResourceID: resource.ID})
	if err != nil {
		t.Fatal(err)
	}
	input := CreateListingRevisionInput{VersionRevisionID: version.ID, DisplayName: "Reviewed metadata", Description: "Example agent description.", PublisherID: publisher.ID, Visibility: VisibilityTenant}
	listing, olderRevision, err := service.CreateListingRevision(ctx, listing.ID, input, listing.Revision)
	if err != nil {
		t.Fatal(err)
	}
	historical, err := service.Submit(ctx, listing.ID)
	if err != nil {
		t.Fatal(err)
	}
	reviewer := identityfixture.WithActor(t.Context(), identity.Actor{
		TenantID: guardrailTenantID, Subject: "independent-reviewer", ActorType: identity.ActorHuman,
		RealmID: fixture.admin.RealmID, MembershipID: "00000000-0000-7000-8000-000000000093", Roles: []identity.Role{identity.RoleReviewer},
	})
	approved, _, err := service.DecideSubmission(reviewer, historical.ID, "approve", "Reviewed the original metadata", historical.Revision)
	if err != nil || approved.State != SubmissionApproved || approved.ListingRevisionID != olderRevision.ID {
		t.Fatalf("historical submission was not retained: %+v, %v", approved, err)
	}
	input.DisplayName = "Updated metadata"
	listing, candidate, err := service.CreateListingRevision(ctx, listing.ID, input, listing.Revision)
	if err != nil || candidate.ID == olderRevision.ID {
		t.Fatalf("new candidate was not created: %+v, %v", candidate, err)
	}
	drafts := PersonalWorkRequest{Queue: "drafts", Limit: 10}
	before, err := service.ListPersonalWork(ctx, drafts)
	if err != nil || len(before) != 2 || before[0].ListingRevisionID != candidate.ID || before[1].VersionRevisionID != unrelated.ID {
		t.Fatalf("historical review hid the new candidate or unrelated draft: %+v, %v", before, err)
	}

	submission, err := service.Submit(ctx, listing.ID)
	if err != nil {
		t.Fatal(err)
	}
	after, err := service.ListPersonalWork(ctx, drafts)
	if err != nil || len(after) != 1 || after[0].ID != before[1].ID || after[0].VersionRevisionID != unrelated.ID {
		t.Fatalf("submitted candidate still in drafts or unrelated draft removed: %+v, %v", after, err)
	}
	submitted, err := service.ListPersonalWork(ctx, PersonalWorkRequest{Queue: "submitted", Limit: 10})
	if err != nil || len(submitted) != 1 || submitted[0].SubmissionID != submission.ID || submitted[0].ListingRevisionID != candidate.ID || submitted[0].VersionRevisionID != version.ID {
		t.Fatalf("submitted queue lost exact candidate: %+v, %v", submitted, err)
	}
}

func TestMyWorkRevisionAttributionAndDraftPointers(t *testing.T) {
	f, _, _, direct, _ := collectionFixture(t)
	a, _ := identity.FromContext(direct)
	own := workOwner{a.TenantID, a.MembershipID, a.RealmID}
	f.repo.workOwners = map[string]workOwner{}
	r := f.repo.resources["00000000-0000-7000-8000-000000000101"]
	empty := r
	empty.ID = "00000000-0000-7000-8000-000000000901"
	f.repo.resources[empty.ID] = empty
	f.repo.workOwners[workAttributionKey("resource", empty.ID, "")] = own
	version := f.repo.versions["00000000-0000-7000-8000-000000000201"]
	version.SealedRevisionID = ""
	f.repo.versions[version.ID] = version
	// Old revision evidence without exact revisionId is deliberately omitted.
	f.repo.indexWorkAudit(AuditEvent{TenantID: a.TenantID, Actor: a.MembershipID, Action: "resource_version.revised", TargetType: "resource_version", TargetID: version.ID, Details: map[string]any{"realmId": a.RealmID, "actorType": "human", "principalType": "catalog_membership"}})
	got, e := f.service.ListPersonalWork(direct, PersonalWorkRequest{Queue: "drafts", Limit: 100})
	if e != nil || len(got) != 1 || got[0].ResourceID != empty.ID {
		t.Fatal(got, e)
	}
	f.repo.workOwners[workAttributionKey("resource_version", version.ID, version.CandidateRevisionID)] = own
	got, e = f.service.ListPersonalWork(direct, PersonalWorkRequest{Queue: "drafts", Limit: 100})
	if e != nil || len(got) != 2 {
		t.Fatal(got, e)
	}
	version.CandidateRevisionID = "different-revision"
	f.repo.versions[version.ID] = version
	got, e = f.service.ListPersonalWork(direct, PersonalWorkRequest{Queue: "drafts", Limit: 100})
	if e != nil || len(got) != 1 {
		t.Fatal("previous revision ownership reused", got, e)
	}
	listing := f.repo.listings["00000000-0000-7000-8000-000000000401"]
	listing.CandidateRevisionID = "00000000-0000-7000-8000-000000000501"
	f.repo.listings[listing.ID] = listing
	f.repo.workOwners[workAttributionKey("catalog_listing", listing.ID, listing.CandidateRevisionID)] = own
	got, e = f.service.ListPersonalWork(direct, PersonalWorkRequest{Queue: "drafts", Limit: 100})
	if e != nil || len(got) != 2 {
		t.Fatal(got, e)
	}
	for _, row := range got {
		if row.Type == "candidate" && (row.CurrentCandidateRevisionID != listing.CandidateRevisionID || row.ListingRevisionID != listing.CandidateRevisionID) {
			t.Fatal("candidate pointer projection drift", row)
		}
	}
}
