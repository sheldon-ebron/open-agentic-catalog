//go:build minikube

package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/database"
)

// Produced by the shared release admission step before the fixture is started.
type upgradeArtifact struct {
	Image         string `json:"image"`
	ImageID       string `json:"imageId"`
	CLI           string `json:"cli"`
	CLISha256     string `json:"cliSha256"`
	Chart         string `json:"chart"`
	ChartSha256   string `json:"chartSha256"`
	Version       string `json:"version"`
	Commit        string `json:"commit"`
	SourceState   string `json:"sourceState"`
	OpenapiSha256 string `json:"openapiSha256"`
}
type upgradeInputs struct {
	Platform  string          `json:"platform"`
	Released  upgradeArtifact `json:"released"`
	Candidate upgradeArtifact `json:"candidate"`
}
type releaseUpgrade struct {
	inputs                               upgradeInputs
	report                               map[string]any
	stage, image, inputPath              string
	output                               *os.File
	seed, namespaceID, privateIdentifier string
}

func (h *harness) readReleaseInputs() error {
	r := &releaseUpgrade{inputPath: os.Getenv("RELEASE_UPGRADE_INPUTS"), stage: "inputs", report: map[string]any{}}
	h.releaseUpgrade = r
	path := os.Getenv("RELEASE_UPGRADE_OUTPUT")
	if !filepath.IsAbs(r.inputPath) || !filepath.IsAbs(path) {
		return errors.New("release upgrade needs absolute inputs and output paths")
	}
	// Reserve a new output so a stale passing report cannot stand in for this run.
	directory, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	r.output, err = directory.OpenFile(filepath.Base(path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	closeErr := directory.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	input, err := os.OpenInRoot(filepath.Dir(r.inputPath), filepath.Base(r.inputPath))
	if err != nil {
		return err
	}
	raw, readErr := io.ReadAll(io.LimitReader(input, 64<<10+1))
	if err := errors.Join(readErr, input.Close()); err != nil {
		return err
	}
	if len(raw) > 64<<10 {
		return errors.New("oversized release admission input")
	}
	if err := json.Unmarshal(raw, &r.inputs); err != nil {
		return err
	}
	if r.inputs.Platform != "linux/amd64" || r.inputs.Released.ImageID == r.inputs.Candidate.ImageID {
		return errors.New("release upgrade needs distinct admitted AMD64 images")
	}
	for _, a := range []upgradeArtifact{r.inputs.Released, r.inputs.Candidate} {
		if a.Image == "" || !strings.HasPrefix(a.ImageID, "sha256:") || !backupDigestPattern.MatchString(strings.TrimPrefix(a.ImageID, "sha256:")) || a.Version == "" || a.Commit == "" || a.SourceState == "" || !backupDigestPattern.MatchString(a.OpenapiSha256) {
			return errors.New("incomplete release artifact identity")
		}
		for path, want := range map[string]string{a.Chart: a.ChartSha256, a.CLI: a.CLISha256} {
			if !filepath.IsAbs(path) {
				return errors.New("release admission requires absolute chart and CLI paths")
			}
			content, err := os.ReadFile(path) // #nosec G304 -- selected local CLI and chart are checked against the admitted digests.
			if err != nil {
				return err
			}
			if fmt.Sprintf("%x", sha256.Sum256(content)) != want {
				return errors.New("admitted release file changed")
			}
		}
	}
	r.report["inputs"] = r.inputs
	r.stage = "cluster-setup"
	return nil
}

func (h *harness) writeReleaseUpgradeResult(runErr, cleanupErr error) error {
	r := h.releaseUpgrade
	if r == nil || r.output == nil {
		return nil
	}
	if slices.Contains(h.report.Checks, "local-postgres-identity-and-http-fixtures") {
		r.report["postgresMajor"] = 18
	}
	r.report["minikubeVersion"] = h.report.MinikubeVersion
	r.report["kubernetesVersion"] = h.report.KubernetesVersion
	r.report["profile"], r.report["checks"], r.report["cleanupPassed"] = h.profile, h.report.Checks, cleanupErr == nil
	r.report["result"] = "passed"
	if runErr != nil || cleanupErr != nil {
		r.report["result"] = "failed"
	}
	if runErr != nil {
		r.report["failedPhase"] = r.stage
		r.report["phaseError"] = h.redactDiagnostic(runErr.Error())
	}
	if cleanupErr != nil {
		r.report["cleanupError"] = h.redactDiagnostic(cleanupErr.Error())
	}
	raw, err := json.MarshalIndent(r.report, "", "  ")
	if err != nil {
		return errors.Join(err, r.output.Close())
	}
	_, writeErr := r.output.Write(append(raw, '\n'))
	return errors.Join(writeErr, r.output.Close())
}

// Verify host-owned evidence after the ordinary harness cleanup has run.
func (h *harness) verifyReleaseCleanup() error {
	if _, err := os.Stat(h.temporary); !errors.Is(err, os.ErrNotExist) || len(h.portForwards) != 0 {
		return errors.New("release fixture directory or forwards remain after cleanup")
	}
	for _, check := range []struct {
		name string
		args []string
	}{
		{h.profile, []string{"container", "ls", "--all", "--filter", "name=" + h.profile, "--format", "{{.Names}}"}},
		{h.network, []string{"network", "ls", "--filter", "name=" + h.network, "--format", "{{.Name}}"}},
	} {
		raw, err := h.runCleanupCommand(15*time.Second, h.options.docker, check.args...)
		if err != nil {
			return err
		}
		if slices.Contains(strings.Fields(string(raw)), check.name) {
			return fmt.Errorf("release fixture %s %q remains after cleanup", check.args[0], check.name)
		}
	}
	return nil
}

func (h *harness) prepareReleaseImages() error {
	r := h.releaseUpgrade
	h.upgradeTarget = "open-agentic-catalog:minikube-release-target-" + h.suffix
	for alias, a := range map[string]upgradeArtifact{h.application: r.inputs.Released, h.upgradeTarget: r.inputs.Candidate} {
		// Tag by verified immutable engine ID. Cleanup only removes our random aliases.
		raw, err := h.run("confirm admitted backend image", h.options.docker, "image", "inspect", "--format", "{{.Os}}/{{.Architecture}} {{.Id}}", a.Image)
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(raw)) != "linux/amd64 "+a.ImageID {
			return errors.New("admitted backend image no longer matches")
		}
		if _, err := h.run("alias admitted backend in owned fixture", h.options.docker, "image", "tag", a.ImageID, alias); err != nil {
			return err
		}
	}
	return nil
}

func (h *harness) runReleaseUpgrade() error {
	r := h.releaseUpgrade
	r.image, h.coordinatorChart = h.application, r.inputs.Released.Chart
	r.stage = "released-install"
	releasedValues, err := h.writeHelmValues("released", "catalog_api")
	if err != nil {
		return err
	}
	releasedHook, err := h.runObservedReleaseDeployment(releasedValues, true, nil)
	if releasedHook.JobUID != "" {
		r.report["releasedHook"] = releasedHook
	}
	if err != nil {
		return err
	}
	if err := h.verifyInstalledWorkloads(); err != nil {
		return err
	}
	released, err := h.releasePlan("released-plan", h.application)
	if err != nil {
		return err
	}
	if len(released) != 55 || !slices.Equal(releasedHook.Applied, released) {
		return errors.New("released ledger differs from the install hook's 55 applied migrations")
	}
	r.report["releasedPlan"] = released
	if err := h.provisionIdentity("provision-primary", primaryTenantID, "tenant-one", "oidc-admin", "tenant_admin,contributor,reviewer,publisher,reader,source_admin,security_reviewer"); err != nil {
		return err
	}
	if err := h.provisionIdentity("provision-other", otherTenantID, "tenant-two", "oidc-other-admin", "tenant_admin"); err != nil {
		return err
	}
	if err := h.issueTokens(); err != nil {
		return err
	}
	r.stage = "released-readback"
	base, stored, err := h.releaseEndpoint(r.inputs.Released, h.application, 1)
	if err != nil {
		return err
	}
	r.report["releasedService"] = stored
	if err := h.bootstrapSmokeIdentities(base); err != nil {
		return err
	}
	smoke, err := h.runSmoke(base, "upgrade-"+h.suffix)
	if err != nil {
		return err
	}
	r.seed = filepath.Join(h.temporary, "upgrade-smoke.json")
	if err := os.WriteFile(r.seed, smoke, 0600); err != nil {
		return err
	}
	r.namespaceID, err = h.createAndReadNamespace(base, "upgrade-private", "Upgrade test")
	if err != nil {
		return err
	}
	private, err := h.writeUpgradeResource(base, "private")
	if err != nil {
		return err
	}
	r.privateIdentifier = private.CanonicalIdentifier
	r.report["privateResourceId"] = private.ID
	draft, err := h.createUpgradeDraft(base, private)
	if err != nil {
		return err
	}
	r.report["privateDraft"] = draft
	if err := h.checkUpgradeClients(base, "released"); err != nil {
		return err
	}

	r.stage = "candidate-preflight"
	r.image, h.coordinatorChart = h.upgradeTarget, r.inputs.Candidate.Chart
	targetValues, err := h.writeHelmValues("candidate", "catalog_api")
	if err != nil {
		return err
	}
	pending, err := h.releasePlan("candidate-plan", h.upgradeTarget)
	if err != nil {
		return err
	}
	if len(pending) <= len(released) || !validUpgradePlan(pending, len(released)) || !slices.Equal(pending[:len(released)], released) {
		return errors.New("candidate owner plan did not preserve released history with migration 56 pending")
	}
	r.report["candidatePreflightPlan"] = slices.Clone(pending)
	access, err := h.releaseRecoveryPoint()
	if err != nil {
		return err
	}
	r.report["recoveryPoint"] = access
	if _, err := h.run("preflight candidate deployment", filepath.Join(h.temporary, "catalog-deploy"), "--check", "--context", h.profile, "--namespace", h.catalogNamespace(), "--release", releaseName, "--chart", h.coordinatorChart, "--values", targetValues, "--helm", h.options.helm, "--kubectl", h.options.kubectl); err != nil {
		return err
	}
	still, err := h.releaseRollout(r.inputs.Released, h.application, 1)
	if err != nil {
		return err
	}
	if !slices.Equal(still, stored.Pods) {
		return errors.New("candidate check disturbed released Pods")
	}

	r.stage = "candidate-upgrade"
	candidateHook, err := h.runObservedReleaseDeployment(targetValues, false, pending[len(released):])
	if candidateHook.JobUID != "" {
		r.report["candidateHook"] = candidateHook
	}
	if err != nil {
		return err
	}
	final, err := h.releasePlan("candidate-final-plan", h.upgradeTarget)
	if err != nil {
		return err
	}
	for i := range pending {
		pending[i].Applied = true
	}
	if !slices.Equal(pending, final) {
		return errors.New("post-upgrade ledger differs from candidate plan")
	}
	r.report["candidateFinalPlan"] = final
	r.stage = "candidate-readback"
	base, current, err := h.releaseEndpoint(r.inputs.Candidate, h.upgradeTarget, 2)
	if err != nil {
		return err
	}
	if stored.VolumeUID != current.VolumeUID || stored.APIInstance == current.APIInstance || stored.WorkerInstance == current.WorkerInstance || stored.ARDProfile != current.ARDProfile || stored.AICatalogProfile != current.AICatalogProfile {
		return errors.New("upgrade did not replace both executions on the original volume")
	}
	r.report["candidateService"] = current
	if err := h.checkUpgradeClients(base, "candidate"); err != nil {
		return err
	}
	if err := h.readUpgradeResource(base, private); err != nil {
		return fmt.Errorf("retained private resource: %w", err)
	}
	if err := h.readUpgradeDraft(base, draft); err != nil {
		return fmt.Errorf("retained private draft: %w", err)
	}
	fresh, err := h.writeUpgradeResource(base, "fresh")
	if err != nil {
		return err
	}
	r.report["freshResourceId"] = fresh.ID
	h.report.Checks = append(h.report.Checks, "released-chart-and-candidate-hook-migration", "both-clients-retained-data-and-fresh-write")
	return nil
}

func (h *harness) releasePlan(name, image string) ([]database.Migration, error) {
	raw, err := h.backupControlImage(name, "catalog-migration-database", image, "migrate", "plan")
	if err != nil {
		return nil, err
	}
	var plan []database.Migration
	err = json.Unmarshal(raw, &plan)
	return plan, err
}

func validUpgradePlan(plan []database.Migration, applied int) bool {
	for i, m := range plan {
		if m.Version != int64(i+1) || m.Name == "" || !backupDigestPattern.MatchString(m.Checksum) || m.Applied != (i < applied) {
			return false
		}
	}
	return true
}

func (h *harness) releaseRecoveryPoint() (string, error) {
	// The dump remains in this owned PostgreSQL Pod until cleanup; never export private rows.
	raw, err := h.kubectl("take release-upgrade recovery point", "-n", h.catalogNamespace(), "exec", "postgres-0", "--", "sh", "-ec", `umask 077
dump=$(mktemp /tmp/upgrade.XXXXXXXX.dump)
pg_dump -U catalog_owner -d catalog -Fc -f "$dump"
pg_restore -l "$dump" > "$dump.list"
grep -q ' TABLE DATA public catalog_schema_migrations ' "$dump.list"
grep -q ' TABLE DATA public resources ' "$dump.list"
sha256sum "$dump" | cut -d' ' -f1`)
	if err != nil {
		return "", err
	}
	digest := strings.TrimSpace(string(raw))
	if !backupDigestPattern.MatchString(digest) {
		return "", errors.New("invalid recovery point digest")
	}
	return digest, nil
}

func (h *harness) checkUpgradeClients(base, phase string) error {
	r := h.releaseUpgrade
	cmd := exec.CommandContext(h.ctx, "python3", "-B", "test/upgrade/readback.py", "--inputs", r.inputPath, "--phase", phase, "--base-url", base, "--seed", r.seed, "--private-identifier", r.privateIdentifier, "--baseline", filepath.Join(h.temporary, "cli-baseline.json")) // #nosec G204 -- fixed helper and admitted private fixture arguments.
	cmd.Dir = h.options.repositoryRoot
	cmd.Env = append(h.environment(), "CATALOG_REMOTE_TOKEN="+h.tokens["reader"], "CATALOG_UPGRADE_PUBLICATION_TOKEN="+h.tokens["admin"])
	var stdout, stderr boundedBuffer
	stdout.limit, stderr.limit = maximumCommandOutput, 4096
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s clients: %w: %s", phase, err, h.redactDiagnostic(stderr.String()))
	}
	if !json.Valid(stdout.bytes) {
		return errors.New("missing client readback results")
	}
	r.report[phase+"Clients"] = json.RawMessage(stdout.bytes)
	return nil
}

func (h *harness) writeUpgradeResource(base, stage string) (catalog.Resource, error) {
	var record catalog.Resource
	id := "urn:air:catalog.example.com:upgrade:" + stage + "-" + h.suffix
	body := map[string]string{"namespaceId": h.releaseUpgrade.namespaceID, "kind": "skill", "canonicalIdentifier": id}
	created, err := h.request(http.MethodPost, base+"/api/v1/resources", h.tokens["contributor"], "upgrade-"+stage+"-"+h.suffix, "", body, nil)
	if err != nil {
		return record, err
	}
	if created.Status != http.StatusCreated || created.Header.Get("Idempotency-Replayed") != "" || json.Unmarshal(created.Body, &record) != nil || record.ID == "" || record.CanonicalIdentifier != id || record.NamespaceID != h.releaseUpgrade.namespaceID || record.TenantID != primaryTenantID || record.Kind != catalog.KindSkill || record.Revision != 1 || created.Header.Get("ETag") != `"rev-1"` || created.Header.Get("Location") != "/api/v1/resources/"+record.ID {
		return record, fmt.Errorf("%s resource create did not produce expected new record (HTTP %d)", stage, created.Status)
	}
	return record, h.readUpgradeResource(base, record)
}

func (h *harness) readUpgradeResource(base string, record catalog.Resource) error {
	got, err := h.request(http.MethodGet, base+"/api/v1/resources/"+record.ID, h.tokens["reader"], "", "", nil, nil)
	if err != nil {
		return err
	}
	var read catalog.Resource
	if got.Status != http.StatusOK || json.Unmarshal(got.Body, &read) != nil || got.Header.Get("ETag") != fmt.Sprintf(`"rev-%d"`, record.Revision) || read.ID != record.ID || read.CanonicalIdentifier != record.CanonicalIdentifier || read.NamespaceID != record.NamespaceID || read.TenantID != record.TenantID || read.Kind != record.Kind || read.Revision != record.Revision {
		return fmt.Errorf("resource independent read disagreed with created identity or revision (HTTP %d)", got.Status)
	}
	return nil
}
