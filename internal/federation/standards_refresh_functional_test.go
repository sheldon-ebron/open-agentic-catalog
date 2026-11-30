//go:build functional

// Standards refresh tests check what readers retain after a real HTTPS sync.
package federation

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/clock"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/id"
)

// Open each current record separately because the inventory lists metadata only.
func currentPeerEntries(t *testing.T, ctx context.Context, manager *Manager, source Source, count int) map[string]Observation {
	t.Helper()
	rows, err := manager.ObservationPage(ctx, ObservationListRequest{SourceID: source.ID, CurrentOnly: true, Limit: 10})
	if err != nil || len(rows) != count {
		t.Fatalf("current entries=%d, want %d, err=%v", len(rows), count, err)
	}
	entries := make(map[string]Observation)
	for _, row := range rows {
		entry, err := manager.GetObservation(ctx, row.ID)
		if err != nil || entry.Compatibility.Structural != "valid" || entry.Freshness != FreshCurrent {
			t.Fatalf("current observation %s: structural=%s, freshness=%s, err=%v", row.Identifier, entry.Compatibility.Structural, entry.Freshness, err)
		}
		entries[entry.Identifier] = entry
	}
	return entries
}

func checkPeerEntry(t *testing.T, entry Observation, name, raw string) {
	t.Helper()
	var normalized struct {
		DisplayName string `json:"displayName"`
	}
	if err := json.Unmarshal(entry.NormalizedEntry, &normalized); err != nil || normalized.DisplayName != name || string(entry.RawEntry) != raw {
		t.Fatalf("observation %s: displayName=%q, raw=%s, want %q, %s, err=%v", entry.ID, normalized.DisplayName, entry.RawEntry, name, raw, err)
	}
}

func TestMalformedAICatalogRefreshPreservesCurrentInventory(t *testing.T) {
	const first = "urn:air:remote.example:demo:weather"
	const second = "urn:air:remote.example:demo:wind"
	const item = `{"identifier":%q,"type":"application/a2a-agent-card+json","displayName":%q,"updatedAt":%q,"data":{"name":"Agent"}}`
	const timestamp = "2026-05-01T10:00:00Z"
	original := fmt.Sprintf(item, first, "Weather", timestamp)
	other := fmt.Sprintf(item, second, "Wind", timestamp)
	changed := fmt.Sprintf(item, first, "New weather", timestamp)
	var phase atomic.Int32
	documents := []string{original + "," + other, fmt.Sprintf(item, first, "New weather", "2026-05-01T10:00:00+24:00"), changed}
	server, outbound := newFederationHTTPSOrigin(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/root.json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", aiCatalogDocumentMediaType)
		_, _ = fmt.Fprintf(w, `{"specVersion":"1.0","entries":[%s]}`, documents[phase.Load()])
	}))
	evidence := &recordingFederationEvidence{}
	manager, err := NewManager(NewMemoryStore(evidence), outbound, clock.Real{}, id.Generator{}, WithEvidenceSink(evidence, true))
	if err != nil {
		t.Fatal(err)
	}
	ctx := auditEvidenceContext()
	source := connectNestedHTTPSSource(t, ctx, manager, server.URL)
	baseline, err := syncNestedHTTPSSource(t, ctx, manager, source, evidence)
	if err != nil || baseline.State != SnapshotComplete {
		t.Fatalf("initial sync: %s, %v", baseline.State, err)
	}
	before := currentPeerEntries(t, ctx, manager, source, 2)
	checkPeerEntry(t, before[first], "Weather", original)
	checkPeerEntry(t, before[second], "Wind", other)

	phase.Store(1)
	failed, err := syncNestedHTTPSSource(t, ctx, manager, source, evidence)
	if err == nil || failed.State != SnapshotFailed || failed.WithdrawalAuthority || failed.Withdrawn != 0 {
		t.Fatalf("malformed refresh: state=%s authority=%t withdrawn=%d, err=%v", failed.State, failed.WithdrawalAuthority, failed.Withdrawn, err)
	}
	stored, err := manager.GetSource(ctx, source.ID)
	if err != nil || stored.LastCompleteSnapshotID != baseline.ID {
		t.Fatalf("last complete snapshot=%q, want %q, err=%v", stored.LastCompleteSnapshotID, baseline.ID, err)
	}
	current := currentPeerEntries(t, ctx, manager, source, 2)
	checkPeerEntry(t, current[first], "Weather", original)
	checkPeerEntry(t, current[second], "Wind", other)

	phase.Store(2)
	recovered, err := syncNestedHTTPSSource(t, ctx, manager, source, evidence)
	if err != nil || recovered.State != SnapshotComplete || !recovered.WithdrawalAuthority || recovered.Withdrawn != 1 || recovered.ID == baseline.ID {
		t.Fatalf("corrected refresh: state=%s authority=%t withdrawn=%d, err=%v", recovered.State, recovered.WithdrawalAuthority, recovered.Withdrawn, err)
	}
	current = currentPeerEntries(t, ctx, manager, source, 1)
	checkPeerEntry(t, current[first], "New weather", changed)
	history, err := manager.GetObservation(ctx, before[second].ID)
	if err != nil || history.Freshness != FreshWithdrawn {
		t.Fatalf("omitted record freshness=%s, err=%v", history.Freshness, err)
	}
	checkPeerEntry(t, history, "Wind", other)
	history, err = manager.GetObservation(ctx, before[first].ID)
	if err != nil {
		t.Fatal(err)
	}
	checkPeerEntry(t, history, "Weather", original)
}

func TestRedirectedARDContextResolvesSiblingOnRefresh(t *testing.T) {
	const identifier = "urn:air:remote.example:demo:weather"
	const item = `{"@context":%q,"identifier":%q,"type":"application/a2a-agent-card+json","label":%q,"data":{"name":"Weather"}}`
	const wind = "urn:air:remote.example:demo:wind"
	names := []string{"First forecast", "Updated forecast", "Current forecast"}
	var phase, correct, wrong, notModified atomic.Int32
	server, outbound := newFederationHTTPSOrigin(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ld+json")
		switch r.URL.Path {
		case "/root.json":
			w.Header().Set("Content-Type", ardDocumentMediaType)
			parent := "https://" + r.Host + "/alias/root.jsonld"
			name := names[phase.Load()]
			entries := []json.RawMessage{
				json.RawMessage(fmt.Sprintf(item, parent, identifier, name)),
				json.RawMessage(fmt.Sprintf(item, parent, wind, "Wind: "+name)),
			}
			if err := json.NewEncoder(w).Encode(map[string][]json.RawMessage{"entries": entries}); err != nil {
				t.Errorf("write peer inventory: %v", err)
			}
		case "/alias/root.jsonld":
			http.Redirect(w, r, "/vocab/root.jsonld", http.StatusFound)
		case "/vocab/root.jsonld":
			ref := "terms.jsonld"
			if phase.Load() == 0 {
				ref = "https://" + r.Host + "/vocab/terms.jsonld"
			} else {
				w.Header().Set("ETag", `"relative-v1"`)
				if r.Header.Get("If-None-Match") == `"relative-v1"` {
					notModified.Add(1)
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
			if err := json.NewEncoder(w).Encode(map[string]string{"@context": ref}); err != nil {
				t.Errorf("write parent context: %v", err)
			}
		case "/vocab/terms.jsonld", "/alias/terms.jsonld":
			term := "displayName"
			if r.URL.Path == "/alias/terms.jsonld" {
				wrong.Add(1)
				term = "description"
			} else {
				correct.Add(1)
			}
			_, _ = fmt.Fprintf(w, `{"@context":{"label":"https://agenticresourcediscovery.org/ns#%s"}}`, term)
		default:
			http.NotFound(w, r)
		}
	}))
	evidence := &recordingFederationEvidence{}
	manager, err := NewManager(NewMemoryStore(evidence), outbound, clock.Real{}, id.Generator{}, WithEvidenceSink(evidence, true))
	if err != nil {
		t.Fatal(err)
	}
	ctx := auditEvidenceContext()
	source := connectNestedHTTPSSource(t, ctx, manager, server.URL)
	var previous string
	for i, name := range names {
		phase.Store(int32(i))
		requests := correct.Load()
		snapshot, err := syncNestedHTTPSSource(t, ctx, manager, source, evidence)
		if err != nil || snapshot.State != SnapshotComplete || snapshot.ID == previous || correct.Load()-requests != 1 || wrong.Load() != 0 {
			t.Fatalf("refresh %d: state=%s sibling requests=%d wrong directory=%d err=%v", i, snapshot.State, correct.Load()-requests, wrong.Load(), err)
		}
		current := currentPeerEntries(t, ctx, manager, source, 2)
		entry := current[identifier]
		if entry.SnapshotID != snapshot.ID {
			t.Fatalf("current observation belongs to %q, want %q", entry.SnapshotID, snapshot.ID)
		}
		parent := server.URL + "/alias/root.jsonld"
		checkPeerEntry(t, entry, name, fmt.Sprintf(item, parent, identifier, name))
		checkPeerEntry(t, current[wind], "Wind: "+name, fmt.Sprintf(item, parent, wind, "Wind: "+name))
		previous = snapshot.ID
	}
	if notModified.Load() == 0 {
		t.Fatal("final refresh did not reuse the redirected parent context")
	}
}
