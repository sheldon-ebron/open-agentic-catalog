//go:build minikube

package main

import (
	"encoding/json"
	"flag"
	"io"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestSearchQualificationFlagSelection(t *testing.T) {
	const replicas = "--search-qualify-replicas=3"
	const hundred = "--search-qualify-rps=100"
	for _, tc := range []struct {
		args     []string
		valid    bool
		replicas int
		rate     int
	}{
		{nil, true, 0, 0},
		{[]string{replicas}, true, 3, 50},
		{[]string{replicas, hundred}, true, 3, 100},
		{[]string{hundred, replicas}, true, 3, 100},
		{[]string{"--search-qualify-rps=50"}, false, 0, 0},
		{[]string{"--search-qualify-rps=0"}, false, 0, 0},
		{[]string{hundred}, false, 0, 0},
	} {
		settings := searchSettings{DatabaseLimits: "1cpu-1gi", Runtime: "reference", MaxConnections: 100}
		flags := flag.NewFlagSet("minikube", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		registerSearchQualificationFlags(flags, &settings)
		err := flags.Parse(tc.args)
		if err == nil {
			err = settings.validate("search-capacity", false, false)
		}
		if (err == nil) != tc.valid || (tc.valid && (settings.QualifyReplicas != tc.replicas || settings.QualifyRPS != tc.rate)) {
			t.Errorf("%v selected %d replicas, %d reads/s, error %v", tc.args, settings.QualifyReplicas, settings.QualifyRPS, err)
		}
	}
}

func TestSearchFixtureUsesLargestInstalledTopologyAndChartValues(t *testing.T) {
	s := searchSettings{DatabaseLimits: "1cpu-2gi", Runtime: "chart", MaxConnections: 100, QualifyReplicas: 2, QualifyRPS: 50}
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

func TestSearchHundredPerSecondFixture(t *testing.T) {
	s := searchSettings{DatabaseLimits: "4cpu-4gi", Runtime: "chart-pool-8", MaxConnections: 200, QualifyReplicas: 3, QualifyRPS: 100}
	if err := s.validate("search-capacity", false, false); err != nil {
		t.Fatal(err)
	}
	cpu, mem := s.limits()
	cores, gib := s.nodeBudget()
	if cpu != "4" || mem != "4Gi" || cores != 8 || gib != 12 {
		t.Fatal("wrong node or writer for larger fixture")
	}
	s.DatabaseLimits = "6cpu-4gi"
	if err := s.validate("search-capacity", false, false); err != nil {
		t.Fatal(err)
	}
	cpu, mem = s.limits()
	cores, gib = s.nodeBudget()
	if cpu != "6" || mem != "4Gi" || cores != 8 || gib != 12 {
		t.Fatal("writer CPU comparison also changed the node or memory")
	}
	s.DatabaseLimits = "2cpu-2gi"
	if cores, gib = s.nodeBudget(); cores != 4 || gib != 6 {
		t.Fatal("original node budget changed")
	}
	s.QualifyReplicas = 0
	if s.validate("search-capacity", false, false) == nil {
		t.Fatal("accepted delivery target without a qualification")
	}
	s.QualifyReplicas = 2
	for _, rate := range []int{0, 99, 101} {
		s.QualifyRPS = rate
		if s.validate("search-capacity", false, false) == nil {
			t.Fatalf("accepted invalid delivery target %d", rate)
		}
	}
}
