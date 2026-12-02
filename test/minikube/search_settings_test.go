//go:build minikube

package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestSearchFixtureUsesLargestInstalledTopologyAndChartValues(t *testing.T) {
	s := searchSettings{DatabaseLimits: "1cpu-2gi", Runtime: "chart", MaxConnections: 100, QualifyReplicas: 2}
	db := searchDatabaseSettings{"18.3", 100, 97, "128MB", "4MB"}
	if s.validate("search-capacity", false, false) != nil || s.checkDatabase(db) != nil || s.validate("basic", false, false) == nil || s.validate("search-capacity", true, false) == nil {
		t.Fatal("wrong settings admission")
	}
	s.QualifyReplicas = 3
	if s.checkDatabase(db) == nil {
		t.Fatal("three-replica install exceeded writer capacity")
	}
	s.QualifyReplicas = 0
	if s.checkDatabase(db) == nil {
		t.Fatal("multi-topology run forgot third API")
	}
	s.QualifyReplicas = 3
	s.MaxConnections = 120
	db.Max = 120
	db.Ordinary = 117
	if err := s.checkDatabase(db); err != nil {
		t.Fatal(err)
	}
	h := &harness{temporary: t.TempDir(), application: "catalog:test", options: options{scenario: "search-capacity", repositoryRoot: filepath.Join("..", ".."), searchSettings: s}}
	path, err := h.writeHelmValues("search", "catalog_api")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- generated in the owned temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		API struct {
			Replicas  int             `json:"replicas"`
			Resources json.RawMessage `json:"resources"`
		} `json:"api"`
		Config map[string]string `json:"configEnv"`
	}
	if err := json.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	if values.API.Replicas != 3 || values.API.Resources != nil {
		t.Fatal("wrong initial topology or resource override")
	}
	for _, key := range []string{"CATALOG_DATABASE_MAX_CONNECTIONS", "CATALOG_WORKER_CONCURRENCY", "CATALOG_WORKER_LEASE_DURATION",
		"CATALOG_WORKER_SOURCE_MAINTENANCE_INTERVAL", "CATALOG_FEDERATION_REQUEST_TIMEOUT"} {
		if _, ok := values.Config[key]; ok {
			t.Fatalf("overrode chart %s", key)
		}
	}
	s.Runtime = "chart-pool-8"
	s.MaxConnections = 100
	if err := s.validate("search-capacity", false, false); err != nil {
		t.Fatal(err)
	}
	if err := s.checkDatabase(searchDatabaseSettings{"18.3", 100, 97, "128MB", "4MB"}); err != nil {
		t.Fatal(err)
	}
	candidate := &harness{temporary: t.TempDir(), application: h.application, options: h.options}
	candidate.options.searchSettings = s
	candidatePath, err := candidate.writeHelmValues("search", "catalog_api")
	if err != nil {
		t.Fatal(err)
	}
	candidateRaw, err := os.ReadFile(candidatePath) // #nosec G304 -- generated in the owned temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	var candidateValues struct {
		Config map[string]string `json:"configEnv"`
	}
	if err := json.Unmarshal(candidateRaw, &candidateValues); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(candidateValues.Config, values.Config) {
		t.Fatal("fixture values must leave the pool override to the operator's Helm example")
	}
	var writer struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Name      string   `json:"name"`
						Args      []string `json:"args"`
						Resources struct {
							Limits map[string]string `json:"limits"`
						} `json:"resources"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	for _, obj := range h.dependencyObjects() {
		if obj["kind"] == "StatefulSet" {
			raw, err := json.Marshal(obj)
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(raw, &writer); err != nil {
				t.Fatal(err)
			}
		}
	}
	cs := writer.Spec.Template.Spec.Containers
	if len(cs) != 1 || cs[0].Name != "postgres" || cs[0].Resources.Limits["cpu"] != "1" || cs[0].Resources.Limits["memory"] != "2Gi" || len(cs[0].Args) != 3 || cs[0].Args[2] != "max_connections=120" {
		t.Fatalf("unexpected writer settings: %+v", cs)
	}
}
