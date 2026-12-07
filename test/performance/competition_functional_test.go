//go:build functional

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

func TestCompetitionExecutablePreservesFailedPreflightEvidence(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/catalog/search" || r.Header.Get("Authorization") != "Bearer local-reader" {
			t.Errorf("unexpected preflight request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	in := ownedCompetitionInput()
	in.API = server.URL
	profile, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	input, output := filepath.Join(dir, "profile.json"), filepath.Join(dir, "workload.json")
	if err := os.WriteFile(input, profile, 0o600); err != nil {
		t.Fatal(err)
	}
	var diagnostic bytes.Buffer
	if code := executeCompetition([]string{input, output}, false, &diagnostic); code != 1 {
		t.Fatalf("failed preflight exited %d: %s", code, diagnostic.String())
	}
	info, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("workload evidence permissions are %o", info.Mode().Perm())
	}
	raw, err := readCompetitionFile(output, competitionReportLimit)
	if err != nil {
		t.Fatal(err)
	}
	var report competitionReport
	if decodeScale(raw, &report) != nil || report.Status != "incomplete" || report.Failure != "credential-oracle-failed" || len(report.Phases) != 0 {
		t.Fatalf("failed preflight report lost its outcome: %+v", report)
	}
}

func TestCompetitionLostEditResponseUsesOriginalCommand(t *testing.T) {
	for _, control := range []struct {
		name          string
		committed     bool
		replayRefused bool
	}{
		{name: "found after loss", committed: true},
		{name: "replay commits"},
		{name: "replay returns unexpected failure", replayRefused: true},
	} {
		t.Run(control.name, func(t *testing.T) {
			in := competitionInput{RunID: "abcdef012345abcdef012345", QuietListing: competitionID(1), QuietRelease: competitionID(2),
				Edit: competitionEdit{VersionRevisionID: competitionID(3), PublisherID: competitionID(4),
					DisplayName: "Competitionprobe", Visibility: "tenant", License: "Apache-2.0"}}
			listing := catalog.CatalogListing{
				ID: in.QuietListing, TenantID: quietTenant, Revision: 5, CandidateRevisionID: competitionID(5), CurrentReleaseID: in.QuietRelease,
			}
			var mutex sync.Mutex
			var revision catalog.ListingRevision
			var submits int
			var originalBinding string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mutex.Lock()
				defer mutex.Unlock()
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/catalog-listings/"+in.QuietListing+"/revisions":
					raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					submits++
					binding := r.Header.Get("Authorization") + "/" + r.Header.Get("Idempotency-Key") + "/" + r.Header.Get("If-Match") + "/" + string(raw)
					if submits == 1 {
						originalBinding = binding
					} else if binding != originalBinding {
						t.Error("replay changed the actor, key, ETag, or body")
						w.WriteHeader(http.StatusConflict)
						return
					}
					if control.committed || submits == 2 {
						listing.Revision++
						listing.CandidateRevisionID = competitionID(6)
						revision = catalog.ListingRevision{ID: listing.CandidateRevisionID, ListingID: listing.ID, TenantID: quietTenant,
							Description: "Owned competition edit pressure", DisplayName: in.Edit.DisplayName,
							VersionRevisionID: in.Edit.VersionRevisionID, PublisherID: in.Edit.PublisherID,
							Visibility: catalog.VisibilityTenant, License: in.Edit.License}
					}
					if submits == 1 {
						w.Header().Set("Content-Length", "100")
						w.WriteHeader(http.StatusCreated)
						_, _ = io.WriteString(w, "{")
						return
					}
					if control.replayRefused {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{"listing": listing, "revision": revision})
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/catalog-listings/"+in.QuietListing:
					if submits > 0 && r.Header.Get("Authorization") != "Bearer second-admin" {
						t.Error("write verification must read independently as the tenant owner")
					}
					w.Header().Set("ETag", fmt.Sprintf(`"rev-%d"`, listing.Revision))
					_ = json.NewEncoder(w).Encode(listing)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/listing-revisions/"+competitionID(6):
					_ = json.NewEncoder(w).Encode(revision)
				default:
					t.Errorf("unexpected fixture request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			in.API = server.URL
			now := time.Now()
			result := measureCompetitionEdit(t.Context(), server.Client(), in, now, now, now.Add(3*time.Second), "pressure")
			mutex.Lock()
			defer mutex.Unlock()
			want := 2
			if control.committed {
				want = 1
			}
			if submits != want || len(result.Attempts) != want || result.Attempts[0] != "transport" {
				t.Fatalf("outcome=%+v submits=%d, want %d", result, submits, want)
			}
			if control.replayRefused {
				if result.Failure != "edit-replay-refused" || result.Attempts[1] != "500" || result.verifiedAttempts() {
					t.Fatalf("unexpected replay failure escaped qualification: %+v", result)
				}
			} else if result.Failure != "" || result.ListingRevision != 6 || !result.verifiedAttempts() {
				t.Fatalf("valid edit could not qualify: %+v", result)
			}
		})
	}
}

func TestCompetitionUncertainEnqueueReadsAuditBeforeReplay(t *testing.T) {
	for _, control := range []struct {
		name, audit, replayAudit, exchanges string
		admitted                            bool
	}{
		{"found", "found", "", "[enqueue audit read-job]", true},
		{"absent", "absent", "", "[enqueue audit replay]", true},
		{"unresolved", "unresolved", "", "[enqueue audit]", false},
		{"lost replay with effect", "absent", "found", "[enqueue audit replay audit read-job]", true},
		{"lost replay without effect", "absent", "absent", "[enqueue audit replay audit]", false},
	} {
		t.Run(control.name, func(t *testing.T) {
			in := competitionInput{RunID: "abcdef012345abcdef012345"}
			source := competitionSource{ID: competitionID(21), Revision: 1}
			job := map[string]any{"id": competitionID(22), "tenantId": quietTenant, "kind": "source.sync", "state": "queued"}
			var mutex sync.Mutex
			var exchanges []string
			var originalBinding string
			var replayed bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mutex.Lock()
				defer mutex.Unlock()
				if r.Header.Get("Authorization") != "Bearer second-admin" {
					t.Error("reconciliation used the wrong tenant actor")
				}
				switch r.URL.Path {
				case "/api/v1/federation/sources/" + source.ID + ":sync":
					raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					binding := r.Method + "/" + r.Header.Get("Idempotency-Key") + "/" + r.Header.Get("If-Match") + "/" + string(raw)
					if len(exchanges) == 0 {
						exchanges = append(exchanges, "enqueue")
						originalBinding = binding
						w.Header().Set("Content-Length", "100")
						w.WriteHeader(http.StatusAccepted)
						_, _ = io.WriteString(w, "{")
						return
					}
					exchanges = append(exchanges, "replay")
					replayed = true
					if originalBinding != binding {
						t.Error("Job replay changed the original command")
					}
					if control.replayAudit != "" {
						w.Header().Set("Content-Length", "100")
						w.WriteHeader(http.StatusAccepted)
						_, _ = io.WriteString(w, "{")
						return
					}
					w.WriteHeader(http.StatusAccepted)
					_ = json.NewEncoder(w).Encode(map[string]any{"job": job, "existing": false})
				case "/api/v1/audit-events":
					exchanges = append(exchanges, "audit")
					q := r.URL.Query()
					if q.Get("targetId") != source.ID || q.Get("action") != "source.sync.requested" || q.Get("targetType") != "federation_source" ||
						q.Get("occurredFrom") == "" || q.Get("limit") != "2" {
						t.Error("retained admission read was not bounded to the exact source and occurrence range")
					}
					items := []any{}
					audit := control.audit
					if replayed {
						audit = control.replayAudit
					}
					switch audit {
					case "found":
						items = append(items, map[string]any{
							"tenantId": quietTenant, "action": "source.sync.requested", "targetType": "federation_source",
							"targetId": source.ID, "at": time.Now(), "details": map[string]any{"facts": map[string]any{
								"jobId": competitionID(22), "sourceRevision": 1, "trigger": "manual", "deduplicated": false,
							}},
						})
					case "unresolved":
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
				case "/api/v1/jobs/" + competitionID(22):
					exchanges = append(exchanges, "read-job")
					_ = json.NewEncoder(w).Encode(job)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			in.API = server.URL
			var row competitionJob
			_, admitted := competitionEnqueue(t.Context(), server.Client(), in, time.Now(), "second-admin", quietTenant, source, "quiet-pressure", &row)
			mutex.Lock()
			defer mutex.Unlock()
			if fmt.Sprint(exchanges) != control.exchanges || admitted != control.admitted || row.verifiedAdmission() != admitted ||
				row.AuditCheck != control.audit || row.ReplayAuditCheck != control.replayAudit || len(row.Attempts) == 0 || row.Attempts[0] != "transport" {
				t.Fatalf("admitted=%t exchanges=%v evidence=%+v", admitted, exchanges, row)
			}
		})
	}
}
