//go:build minikube

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

// These are budgets for the owned Search fixture, independent of production configuration.
type searchSettings struct {
	DatabaseLimits  string `json:"databaseLimits"`
	MaxConnections  int    `json:"postgresMaxConnections"`
	Runtime         string `json:"runtimeSettings"`
	QualifyRPS      int    `json:"qualificationDeliveredRps,omitempty"`
	QualifyReplicas int    `json:"qualificationReplicas,omitempty"`
}

func registerSearchQualificationFlags(flags *flag.FlagSet, s *searchSettings) {
	flags.Func("search-qualify-rps", "completed workload reads per second with --search-qualify-replicas (50 by default, or 100)", func(value string) error {
		rate, err := strconv.Atoi(value)
		if err != nil || !arrival.ValidDeliveryTarget(rate) {
			return errors.New("qualification requires 50 or 100 completed reads/s")
		}
		s.QualifyRPS = rate
		return nil
	})
	flags.Func("search-qualify-replicas", "fixed-rate qualification at two or three API replicas", func(value string) error {
		switch value {
		case "2":
			s.QualifyReplicas = 2
		case "3":
			s.QualifyReplicas = 3
		default:
			return errors.New("qualification requires two or three replicas")
		}
		if s.QualifyRPS == 0 {
			s.QualifyRPS = 50
		}
		return nil
	})
}

func (s searchSettings) validate(scenario string, steady, spike bool) error {
	if s.DatabaseLimits != "1cpu-1gi" && s.DatabaseLimits != "1cpu-2gi" && s.DatabaseLimits != "2cpu-2gi" && s.DatabaseLimits != "4cpu-4gi" && s.DatabaseLimits != "6cpu-4gi" {
		return errors.New("unknown Search database limits")
	}
	if (s.Runtime != "reference" && !s.chartRuntime()) || s.MaxConnections < 100 || s.MaxConnections > 256 {
		return errors.New("invalid Search runtime settings or database connection budget")
	}
	if (s.QualifyReplicas == 0 && s.QualifyRPS != 0) || (s.QualifyReplicas != 0 && !arrival.ValidDeliveryTarget(s.QualifyRPS)) {
		return errors.New("select 50 or 100 delivered reads/s for a fixed-replica qualification")
	}
	if s.QualifyReplicas != 0 && (s.QualifyReplicas != 2 && s.QualifyReplicas != 3 || steady || spike) {
		return errors.New("search qualification requires a separate two- or three-API deployment")
	}
	if scenario != "search-capacity" && (s.DatabaseLimits != "1cpu-1gi" || s.Runtime != "reference" || s.MaxConnections != 100 || s.QualifyReplicas != 0) {
		return errors.New("search settings require the search-capacity scenario")
	}
	return nil
}

func (s searchSettings) limits() (cpu, memory string) {
	switch s.DatabaseLimits {
	case "1cpu-2gi":
		return "1", "2Gi"
	case "6cpu-4gi":
		return "6", "4Gi"
	case "4cpu-4gi":
		return "4", "4Gi"
	case "2cpu-2gi":
		return "2", "2Gi"
	default:
		return "1", "1Gi"
	}
}

// The larger writer shares its node with the APIs, workers and load generator.
func (s searchSettings) nodeBudget() (cpus int, memoryGiB int64) {
	if s.DatabaseLimits == "4cpu-4gi" || s.DatabaseLimits == "6cpu-4gi" {
		return 8, 12
	}
	return 4, 6
}

func (s searchSettings) chartRuntime() bool {
	return s.Runtime == "chart" || s.Runtime == "chart-pool-8"
}

func (s searchSettings) pool() int {
	if s.Runtime == "chart" {
		return 20
	}
	return 8
}

func (s searchSettings) replicas() []int {
	if s.QualifyReplicas != 0 {
		return []int{s.QualifyReplicas}
	}
	return []int{2, 3}
}

type searchSource struct {
	Commit string `json:"commit"`
	Digest string `json:"sourceDigest"`
}

func (h *harness) readSearchSource() (searchSource, error) {
	var source searchSource
	raw, err := h.run("fingerprint Search source", "python3", "-B", "test/performance/runner.py", "source")
	if err == nil {
		err = json.Unmarshal(raw, &source)
	}
	if err == nil && (len(source.Commit) != 40 || len(source.Digest) != 71) {
		err = errors.New("invalid Search source identity")
	}
	return source, err
}

type searchDatabaseSettings struct {
	Version       string `json:"version"`
	Max           int    `json:"maxConnections"`
	Ordinary      int    `json:"ordinaryConnections"`
	SharedBuffers string `json:"sharedBuffers"`
	WorkMem       string `json:"workMem"`
}

func (s searchSettings) checkDatabase(db searchDatabaseSettings) error {
	replicas := s.replicas()
	needed := (replicas[len(replicas)-1]+2)*s.pool() + 4 + 10
	if db.Max != s.MaxConnections || db.Ordinary > db.Max || !strings.HasPrefix(db.Version, "18.") || db.SharedBuffers == "" || db.WorkMem == "" {
		return errors.New("unexpected live Search database settings")
	}
	if db.Ordinary < needed {
		return fmt.Errorf("search fixture requires %d ordinary PostgreSQL slots, found %d", needed, db.Ordinary)
	}
	return nil
}

func (h *harness) readSearchSettings(report *searchReferenceReport) error {
	const query = `SELECT json_build_object('version',current_setting('server_version'),'maxConnections',current_setting('max_connections')::int,'ordinaryConnections',current_setting('max_connections')::int-current_setting('superuser_reserved_connections')::int-current_setting('reserved_connections')::int,'sharedBuffers',current_setting('shared_buffers'),'workMem',current_setting('work_mem'))`
	raw, err := h.drainSQL(h.ctx, query)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(raw, &report.Database); err != nil {
		return err
	}
	report.OrdinaryConnections = report.Database.Ordinary
	if err = report.Settings.checkDatabase(report.Database); err != nil {
		return err
	}
	raw, err = h.kubectl("verify installed Search runtime settings", "-n", namespace, "get", "configmap/catalog", "-o", "json")
	if err != nil {
		return err
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err = json.Unmarshal(raw, &cm); err != nil {
		return err
	}
	workers, lease := "2", "10s"
	if report.Settings.chartRuntime() {
		workers, lease = "16", "30s"
	}
	report.WorkerConcurrency = cm.Data["CATALOG_WORKER_CONCURRENCY"]
	report.WorkerLease = cm.Data["CATALOG_WORKER_LEASE_DURATION"]
	if cm.Data["CATALOG_DATABASE_MAX_CONNECTIONS"] != strconv.Itoa(report.PoolPerRuntime) || report.WorkerConcurrency != workers || report.WorkerLease != lease {
		return errors.New("installed Search runtime settings differ from selection")
	}
	return nil
}
