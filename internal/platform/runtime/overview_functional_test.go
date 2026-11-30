//go:build functional

package runtime

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
)

func TestComposedMemoryOverviewKeepsJobStoreReadMethods(t *testing.T) {
	cfg := localRuntimeConfig()
	first := cfg.Discovery.Hosts[0]
	second := config.DiscoveryHost{Host: "second.example.com", PublisherDomain: "second.example.com", Mode: first.Mode, TenantID: "00000000-0000-7000-8000-000000000002"}
	cfg.Discovery.Hosts = append(cfg.Discovery.Hosts, second)
	cfg.Auth.DevelopmentTokens["first"] = config.DevelopmentUser{Subject: "first", TenantID: first.TenantID, RoleTemplates: []string{"publication_admin"}}
	cfg.Auth.DevelopmentTokens["second"] = config.DevelopmentUser{Subject: "second", TenantID: second.TenantID, RoleTemplates: []string{"publication_admin"}}
	cfg.Auth.DevelopmentTokens["source-admin"] = config.DevelopmentUser{Subject: "source-admin", TenantID: first.TenantID, Roles: []identity.Role{identity.RoleSourceAdmin}}
	runtime, err := Build(t.Context(), BuildOptions{ConfigPath: writeRuntimeConfig(t, cfg), Role: config.RoleAPI, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()

	read := func(token, name string, dest any) {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/overview/"+name, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		runtime.HTTP.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s overview for %s: HTTP %d, cache %q, body %s", name, token, response.Code, response.Header().Get("Cache-Control"), response.Body)
		}
		if err := json.Unmarshal(response.Body.Bytes(), dest); err != nil {
			t.Fatal(err)
		}
	}
	enqueue := func(token string, binding config.DiscoveryHost, key string) string {
		t.Helper()
		actor, err := runtime.Authenticator.Authenticate(t.Context(), token)
		if err != nil {
			t.Fatal(err)
		}
		job, reused, err := runtime.Jobs.Enqueue(identity.WithActor(t.Context(), actor), jobs.EnqueueInput{
			Kind: "publication.generate", Payload: json.RawMessage(`{"host":"` + binding.Host + `"}`), DeduplicationKey: key,
		})
		if err != nil || reused || !identity.ValidTenantID(job.ID) || job.TenantID != binding.TenantID || job.State != jobs.StateQueued {
			t.Fatalf("enqueue %s: job=%+v reused=%t err=%v", key, job, reused, err)
		}
		return job.ID
	}

	a := enqueue("first", first, "first-publication")
	b := enqueue("second", second, "second-publication")
	c := enqueue("second", second, "second-publication-again")
	if a == b || a == c || b == c {
		t.Fatal("distinct publications received the same Job ID")
	}
	// Pointers distinguish a real zero from an omitted field after cancellation.
	type count struct{ Value *int }
	requireCount := func(label string, got *int, want int) {
		t.Helper()
		if got == nil {
			t.Fatalf("%s count is missing", label)
		}
		if *got != want {
			t.Fatalf("%s count = %d, want %d", label, *got, want)
		}
	}
	checkJobs := func(token, tenant string, total, due, queued, cancelled int) {
		t.Helper()
		var response struct {
			TenantID   string
			Total, Due count
			Kinds      []struct {
				Kind   string
				States []struct {
					State jobs.State
					Count *int
				}
			}
		}
		read(token, "jobs", &response)
		if response.TenantID != tenant {
			t.Fatalf("Job overview tenant = %q, want %q", response.TenantID, tenant)
		}
		requireCount(token+" total", response.Total.Value, total)
		requireCount(token+" due", response.Due.Value, due)
		if len(response.Kinds) != 1 || response.Kinds[0].Kind != "publication.generate" {
			t.Fatalf("%s publication administrator saw unexpected Job kinds: %+v", token, response.Kinds)
		}
		counts := map[jobs.State]*int{}
		for _, row := range response.Kinds[0].States {
			if _, exists := counts[row.State]; exists {
				t.Fatalf("%s: duplicate publication state %q", token, row.State)
			}
			counts[row.State] = row.Count
		}
		requireCount(token+" queued", counts[jobs.StateQueued], queued)
		requireCount(token+" cancelled", counts[jobs.StateCancelled], cancelled)
	}
	checkJobs("first", first.TenantID, 1, 1, 1, 0)
	checkJobs("second", second.TenantID, 2, 2, 2, 0)
	actor, err := runtime.Authenticator.Authenticate(t.Context(), "first")
	if err != nil {
		t.Fatal(err)
	}
	job, err := runtime.Jobs.Cancel(identity.WithActor(t.Context(), actor), a, "Cancel the first publication")
	if err != nil || job.ID != a || job.State != jobs.StateCancelled {
		t.Fatalf("cancel first publication: job=%+v err=%v", job, err)
	}
	checkJobs("first", first.TenantID, 1, 0, 0, 1)
	checkJobs("second", second.TenantID, 2, 2, 2, 0)

	var sources struct {
		TenantID string
		Total    count
	}
	read("source-admin", "sources", &sources)
	if sources.TenantID != first.TenantID {
		t.Fatalf("source overview tenant = %q, want %q", sources.TenantID, first.TenantID)
	}
	requireCount("sources", sources.Total.Value, 0)
}
