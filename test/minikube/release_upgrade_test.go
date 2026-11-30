//go:build minikube

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/database"
)

func TestReleaseHookBindsTheRunningOwnerJobAndImage(t *testing.T) {
	const pod = `{"items":[{"metadata":{"name":"catalog-migrate-ab","uid":"pod-1","ownerReferences":[{"uid":"job-1","kind":"Job","name":"catalog-migrate","controller":true}]},"spec":{"serviceAccountName":"catalog-migration","containers":[{"name":"migrate","image":"owned:candidate"}]},"status":{"phase":"Running","podIP":"10.244.0.9","containerStatuses":[{"name":"migrate","imageID":"sha256:actual","state":{"running":{}}}]}}]}`
	got, err := runningReleaseHook("job-1", []byte(pod), "owned:candidate", "sha256:actual", "10.244.0.9")
	if err != nil || got.PodUID != "pod-1" || got.JobUID != "job-1" || got.ImageID != "sha256:actual" {
		t.Fatalf("unexpected evidence %+v, %v", got, err)
	}
	if _, err := runningReleaseHook("job-1", []byte(pod), "owned:candidate", "sha256:actual", "10.244.0.11"); err == nil {
		t.Fatal("accepted a different owner process blocked on the ledger")
	}
	for _, v := range []string{"job-1", "catalog-migration", "owned:candidate", "sha256:actual", "true", "Running", "running", "10.244.0.9"} {
		modified := strings.ReplaceAll(pod, v, "null")
		if v == "true" {
			modified = strings.ReplaceAll(pod, v, "false")
		}
		if _, err := runningReleaseHook("job-1", []byte(modified), "owned:candidate", "sha256:actual", "10.244.0.9"); err == nil {
			t.Fatalf("accepted altered %s", v)
		}
	}
}

func TestReleaseHookRequiresTheExactPendingMigrationsAndBothRoleReports(t *testing.T) {
	migration := database.Migration{Version: 56, Name: "000056_forward.sql", Checksum: strings.Repeat("a", 64)}
	pending := []database.Migration{migration}
	migration.Applied = true
	api := database.RuntimePrivilegeReport{RuntimeRole: "api", DatabaseRole: "catalog_api", Schema: "public", Compliant: true, ManifestVersion: 1}
	worker := database.RuntimePrivilegeReport{RuntimeRole: "worker", DatabaseRole: "catalog_worker", Schema: "public", Compliant: true, ManifestVersion: 1}
	hook := releaseHook{Pod: "owner"}
	var payload = struct {
		Applied           []database.Migration              `json:"applied"`
		RuntimePrivileges []database.RuntimePrivilegeReport `json:"runtimePrivileges"`
	}{[]database.Migration{migration}, []database.RuntimePrivilegeReport{api, worker}}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := hook.readApply(raw, false, pending); err != nil || hook.Pod != "owner" || len(hook.Applied) != 1 || hook.Applied[0] != migration {
		t.Fatalf("valid actual hook evidence rejected: %+v %v", hook, err)
	}
	for _, tc := range []struct{ old, new string }{{"catalog_worker", "catalog_api"}, {"\"runtimeRole\":\"worker\"", "\"runtimeRole\":\"api\""}, {"\"schema\":\"public\"", "\"schema\":\"different\""}, {"\"compliant\":true", "\"compliant\":false"}, {"\"version\":56", "\"version\":55"}, {"\"applied\":true", "\"applied\":false"}} {
		s := strings.ReplaceAll(string(raw), tc.old, tc.new)
		if err := hook.readApply([]byte(s), false, pending); err == nil {
			t.Fatalf("accepted change to %s", tc.old)
		}
	}
	if err := hook.readApply(raw, false, nil); err == nil {
		t.Fatal("accepted applied SQL when none pending")
	}
	if err := hook.readApply(raw, true, nil); err == nil {
		t.Fatal("accepted one migration as released install")
	}
}

func TestReleaseInputsDoNotOverwriteAnUnownedReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(path, []byte("prior"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELEASE_UPGRADE_OUTPUT", path)
	for _, input := range []string{"relative", filepath.Join(t.TempDir(), "inputs.json")} {
		t.Setenv("RELEASE_UPGRADE_INPUTS", input)
		h := &harness{}
		err := h.readReleaseInputs()
		if err == nil {
			t.Fatal("accepted invalid input")
		}
		if err := h.writeReleaseUpgradeResult(err, errors.New("fixture failure")); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path) // #nosec G304 -- exclusively the file created in t.TempDir above.
		if err != nil || string(got) != "prior" {
			t.Fatal("failed run replaced another report")
		}
	}
}

func TestUpgradePlanRequiresTheReleasedPrefixAndPendingSuffix(t *testing.T) {
	rows := make([]database.Migration, 0, 56)
	for i := range 56 {
		rows = append(rows, database.Migration{Version: int64(i + 1), Name: fmt.Sprintf("%06d_example.sql", i+1), Checksum: strings.Repeat("1", 64), Applied: i < 55})
	}
	if !validUpgradePlan(rows, 55) {
		t.Fatal("released prefix should pass")
	}
	rows[55].Applied = true
	if validUpgradePlan(rows, 55) {
		t.Fatal("already advanced fixture passed as a real upgrade")
	}
	rows[55].Applied = false
	rows[0].Version = 2
	if validUpgradePlan(rows, 55) {
		t.Fatal("missing migration passed")
	}
}
