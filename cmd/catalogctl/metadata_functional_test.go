//go:build functional

// Metadata functional tests own their CLI process, Catalog, listeners and disposable files.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/artwork"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
)

// TestMetadataCLIRealAPI owns all fixture mutations and cleanup.
// It requires read-only CLI A/B/C plans, correct saved locations and refusal without commands or image requests.
func TestMetadataCLIRealAPI(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	binary := buildCatalogctlProcessBinary(t, ctx)
	runtime, server, archiveOrigin, _, writes := configuredDemoRuntime(t)
	seed, err := executeExpandedDemo(ctx, server.URL, filepath.Join(canonicalTempDir(t), "seed.json"), archiveOrigin, false)
	if err != nil {
		t.Fatal(err)
	}
	contributor, err := runtime.Authenticator.Authenticate(ctx, "local-contributor")
	if err != nil {
		t.Fatal(err)
	}
	author := identity.WithActor(ctx, contributor)
	token := clientSkillToken(t, "local-contributor")
	read := func(path string, target any) {
		t.Helper()
		response, err := requestRemote(ctx, remoteOptions{baseURL: server.URL, tokenFile: token, timeout: 20 * time.Second, maxResponseBytes: metadataMaxResponseBytes, path: path})
		if err != nil || json.Unmarshal(response.Data, target) != nil {
			t.Fatal("owned API read", path, err)
		}
	}
	var listings []catalog.CatalogListing
	var candidates []catalog.ListingRevision
	seen := map[string]bool{}
	for _, item := range seed.Items {
		if item.ListingID == "" || seen[item.ListingID] {
			continue
		}
		var listing catalog.CatalogListing
		read("/api/v1/catalog-listings/"+item.ListingID, &listing)
		var revision catalog.ListingRevision
		read("/api/v1/listing-revisions/"+listing.CandidateRevisionID, &revision)
		if len(listings) > 0 && listing.NamespaceID != listings[0].NamespaceID {
			continue
		}
		i := len(listings)
		input := catalog.CreateListingRevisionInput{VersionRevisionID: revision.VersionRevisionID, DisplayName: "PRIVATE_METADATA_SENTINEL", Description: "Preserve this private description", Tags: [][]string{{"agent"}, {"orders", "tooling"}, {"orders", "skill"}}[i], Categories: [][]string{{"support"}, {"integration"}, {"operations"}}[i], PublisherID: revision.PublisherID, Visibility: catalog.VisibilityTenant, Extensions: map[string]any{"test": json.Number("9007199254740993")}}
		listing, revision, err = runtime.Catalog.CreateListingRevision(author, listing.ID, input, listing.Revision)
		if err != nil {
			t.Fatal("prepare disposable candidate", err)
		}

		listings = append(listings, listing)
		candidates = append(candidates, revision)
		seen[item.ListingID] = true
		if len(listings) == 3 {
			break
		}
	}
	if len(listings) != 3 {
		t.Fatal("three owned Listings unavailable")
	}
	// Remove the reader's broad role and grant only exact-Namespace read/content.
	admin, err := runtime.Authenticator.Authenticate(ctx, "local-admin")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := runtime.Authenticator.Authenticate(ctx, "local-reader")
	if err != nil {
		t.Fatal(err)
	}
	adminCtx := identity.WithActor(ctx, admin)
	assignments, err := runtime.Identity.ListRoleAssignments(adminCtx, identity.RoleAssignmentListRequest{MembershipID: reader.MembershipID, Limit: 100})
	if err != nil || len(assignments) != 1 {
		t.Fatal("owned reader assignment", err)
	}
	if _, err = runtime.Identity.RevokeRole(adminCtx, assignments[0].ID, "Test metadata read authority", "metadata-revoke", assignments[0].Revision); err != nil {
		t.Fatal(err)
	}
	role, err := runtime.Identity.SaveRoleDefinition(adminCtx, "", 0, identity.RoleDefinitionInput{Name: "Metadata preview reader", Permissions: []identity.Permission{"resource.read", "resource.read_content"}, Reason: "Test exact metadata preview"}, false, "metadata-role")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runtime.Identity.GrantAuthorizationAssignment(adminCtx, identity.AccessAssignmentInput{MembershipID: reader.MembershipID, RoleDefinitionID: role.ID, NamespaceID: listings[0].NamespaceID, Reason: "Test metadata read authority"}, "metadata-grant"); err != nil {
		t.Fatal(err)
	}
	token = clientSkillToken(t, "local-reader")
	run := func(t *testing.T, success bool, origin, plan string, selection ...string) []byte {
		t.Helper()
		args := append([]string{"metadata", "preview", "--base-url", origin, "--token-file", token, "--plan-file", plan, "--add-tag", " Orders ", "--add-category", "operations"}, selection...)
		command := exec.CommandContext(ctx, binary, args...) // #nosec G204,G702 -- owned CLI, loopback API and disposable paths.
		command.Env = catalogctlProcessEnvironment(t)
		var stdout, stderr bytes.Buffer
		command.Stdout, command.Stderr = &stdout, &stderr
		err := command.Run()
		if (err == nil) != success || success && stderr.Len() != 0 || !success && (stdout.Len() != 0 || stderr.Len() == 0) || strings.Contains(stdout.String(), "PRIVATE_METADATA_SENTINEL") || strings.Contains(stderr.String(), "PRIVATE_METADATA_SENTINEL") {
			t.Fatalf("metadata CLI: %v stdout=%s stderr=%s", err, &stdout, &stderr)
		}
		return stdout.Bytes()
	}
	selection := make([]string, 0, 2*len(listings))
	for _, listing := range listings {
		selection = append(selection, "--listing-id", listing.ID)
	}
	baseline := writes.Load()
	planPath := filepath.Join(canonicalTempDir(t), "private", "plan.json")
	stdout := run(t, true, server.URL, planPath, selection...)
	var report struct {
		PlanFile string `json:"planFile"`
		Selected int    `json:"selected"`
		Changed  int    `json:"changed"`
		NoOp     int    `json:"noOp"`
	}
	if json.Unmarshal(stdout, &report) != nil || report.Selected != 3 || report.Changed != 2 || report.NoOp != 1 || report.PlanFile != planPath {
		t.Fatal("incorrect A/B/C preview", string(stdout))
	}
	raw, err := os.ReadFile(planPath) // #nosec G304 -- Invocation-owned private plan, never an API-selected path.
	if err != nil {
		t.Fatal(err)
	}
	file, err := decodeMetadataPlan(raw)
	if err != nil {
		t.Fatal(err)
	}
	if file.Plan.Principal.Subject != reader.Subject || file.Plan.Items[2].ProposedRequest != nil {
		t.Fatal("wrong identity or executable no-op")
	}
	for i, item := range file.Plan.Items {
		if item.Base.CandidateRevisionID != candidates[i].ID {
			t.Fatal("preview used published rather than current metadata")
		}
		if i < 2 && item.ProposedRequest.VersionRevisionID != candidates[i].VersionRevisionID {
			t.Fatal("content binding changed")
		}
	}
	run(t, false, server.URL, planPath, selection...)
	after, _ := os.ReadFile(planPath) // #nosec G304 -- Re-read the owned plan to prove no overwrite.
	if !bytes.Equal(raw, after) {
		t.Fatal("existing plan overwritten")
	}
	// Resolve a relative flag to the absolute private file actually published.
	absolutePlan := filepath.Join(canonicalTempDir(t), "private", "relative.json")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relativePlan, err := filepath.Rel(cwd, absolutePlan)
	if err != nil {
		t.Fatal(err)
	}
	var relativeReport struct {
		PlanFile string `json:"planFile"`
	}
	if json.Unmarshal(run(t, true, server.URL, relativePlan, selection...), &relativeReport) != nil || relativeReport.PlanFile != absolutePlan {
		t.Fatal("relative destination was not reported as the saved absolute path")
	}
	if _, err := os.Stat(relativeReport.PlanFile); err != nil {
		t.Fatal("reported plan location does not exist", err)
	}
	// The file selector uses the same ordering and normalization.
	selectionPath := filepath.Join(canonicalTempDir(t), "selection.json")
	selected := make([]map[string]string, 0, len(listings))
	for _, listing := range listings {
		selected = append(selected, map[string]string{"listingId": strings.ToUpper(listing.ID)})
	}
	selectedJSON, err := json.Marshal(map[string]any{"format": 1, "items": selected})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selectionPath, selectedJSON, 0600); err != nil {
		t.Fatal(err)
	}
	run(t, true, server.URL, filepath.Join(canonicalTempDir(t), "private", "plan.json"), "--selection-file", selectionPath)

	outputFailure := filepath.Join(canonicalTempDir(t), "private", "plan.json")
	args := append([]string{"preview", "--base-url", server.URL, "--token-file", token, "--plan-file", outputFailure, "--add-tag", "orders", "--add-category", "operations"}, selection...)
	if err := runMetadata(ctx, args, metadataShortWriter{}); err == nil {
		t.Fatal("output failure was ignored")
	}
	failedOutputPlan, err := os.ReadFile(outputFailure) // #nosec G304 -- Inspect only the invocation-owned output-failure fixture.
	if err != nil {
		t.Fatal("output failure lost the completed plan", err)
	}
	if _, err := decodeMetadataPlan(failedOutputPlan); err != nil {
		t.Fatal("output failure left an incomplete plan", err)
	}
	// Owned response interposition exercises refusal across a real process/HTTP
	// boundary. It changes no retained candidate and makes no image request.
	for _, fault := range []string{"stale", "artwork no-op", "private problem"} {
		t.Run(fault, func(t *testing.T) {
			var calls, images atomic.Int64
			image := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { images.Add(1); w.WriteHeader(http.StatusNotFound) }))
			defer image.Close()
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("preview attempted mutation")
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				if fault == "private problem" && r.URL.Path == "/api/v1/listing-revisions/"+candidates[0].ID {
					calls.Add(1)
					w.Header().Set("Content-Type", "application/problem+json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"code":"INVALID_ARGUMENT","detail":"PRIVATE_METADATA_SENTINEL"}`))
					return
				}
				capture := httptest.NewRecorder()
				runtime.HTTP.Handler().ServeHTTP(capture, r)
				for k, values := range capture.Header() {
					w.Header()[k] = values
				}
				body := capture.Body.Bytes()
				if fault == "stale" && r.URL.Path == "/api/v1/catalog-listings/"+listings[0].ID && calls.Add(1) == 2 {
					w.Header().Set("ETag", `"rev-999"`)
				}
				if fault == "artwork no-op" && r.URL.Path == "/api/v1/listing-revisions/"+candidates[2].ID {
					revision := candidates[2]
					revision.Extensions = map[string]any{artwork.IRI: map[string]any{"icon": image.URL}}
					metadataTestBindDigest(t, &revision)
					body, _ = json.Marshal(revision)
				}
				w.WriteHeader(capture.Code)
				_, _ = w.Write(body)
			}))
			defer gateway.Close()
			path := filepath.Join(canonicalTempDir(t), "private", "plan.json")
			run(t, false, gateway.URL, path, selection...)
			if _, err := os.Stat(path); !os.IsNotExist(err) || images.Load() != 0 {
				t.Fatal("refusal created plan or fetched image")
			}
			if fault == "private problem" && calls.Load() != 1 {
				t.Fatal("preview did not reach the failing candidate read exactly once")
			}
		})
	}
	if _, err = runtime.Identity.SaveRoleDefinition(adminCtx, role.ID, role.Revision, identity.RoleDefinitionInput{Name: role.Name, Permissions: []identity.Permission{"resource.read"}, Reason: "Test metadata permission loss"}, false, "metadata-role-revoke"); err != nil {
		t.Fatal(err)
	}
	refused := filepath.Join(canonicalTempDir(t), "private", "plan.json")
	run(t, false, server.URL, refused, selection...)
	if _, err := os.Stat(refused); !os.IsNotExist(err) {
		t.Fatal("denied read created plan")
	}

	token = clientSkillToken(t, "other-tenant-admin")
	otherTenant := filepath.Join(canonicalTempDir(t), "private", "plan.json")
	run(t, false, server.URL, otherTenant, selection...)
	if _, err := os.Stat(otherTenant); !os.IsNotExist(err) {
		t.Fatal("cross-tenant preview created a plan")
	}
	if writes.Load() != baseline {
		t.Fatal("preview allocated a command or mutated the API")
	}
}
