//go:build minikube

package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

type searchReferenceReport struct {
	Settings            searchSettings         `json:"selectedSettings"`
	Source              searchSource           `json:"source"`
	Database            searchDatabaseSettings `json:"database"`
	WorkerConcurrency   string                 `json:"workerConcurrency"`
	WorkerLease         string                 `json:"workerLeaseDuration"`
	Spike               *spikeCampaign         `json:"spike,omitempty"`
	Sustained           *steadyCampaign        `json:"sustained,omitempty"`
	GeneratorVerified   bool                   `json:"generatorVerified"`
	CleanupPassed       bool                   `json:"cleanupPassed"`
	Local               int                    `json:"localReleases"`
	Indexed             int                    `json:"indexedGroups"`
	Matched             int                    `json:"commonMatches"`
	PageSize            int                    `json:"pageSize"`
	Service             string                 `json:"clusterIP"`
	OrdinaryConnections int                    `json:"ordinaryConnections"`
	PoolPerRuntime      int                    `json:"poolPerRuntime"`
	DriverLimits        referenceNodeLimits    `json:"dockerNodeLimits"`
	KernelCPUQuota      string                 `json:"nodeCpuMax"`
	KernelMemoryMax     string                 `json:"nodeMemoryMax"`
	NodeAllocatable     string                 `json:"nodeAllocatable"`
	NodeCapacity        string                 `json:"nodeCapacity"`
	Storage             string                 `json:"postgresVolume"`
	Resources           map[string]string      `json:"podResources"`
	Stages              []referenceStage       `json:"stages"`
}

// Docker and Kubernetes can report different CPU and memory budgets on the same node.
type referenceNodeLimits struct {
	NanoCPUs    int64 `json:"nanoCpus"`
	CPUQuota    int64 `json:"cpuQuota"`
	CPUPeriod   int64 `json:"cpuPeriod"`
	MemoryBytes int64 `json:"memoryBytes"`
}

type referenceStage struct {
	Load        *arrival.Qualification `json:"load,omitempty"`
	LoadByPod   map[string]int         `json:"loadSearchRequestsByPod,omitempty"`
	APIReplicas int                    `json:"apiReplicas"`
	Digest      string                 `json:"pageSha256"`
	ByPod       map[string]int         `json:"searchRequestsByPod"`
}

const referenceClient = "search-reference-client"

func (h *harness) scaleReferenceRole(role string, replicas int) error {
	name := "deployment/catalog-" + role
	if _, err := h.kubectl("set reference "+role+" replicas", "-n", namespace, "scale", name, "--replicas="+strconv.Itoa(replicas)); err != nil {
		return err
	}
	if replicas == 0 {
		_, err := h.kubectl("wait for worker removal before seed", "-n", namespace, "wait", "--for=delete", "pods", "-l", "app.kubernetes.io/instance=catalog,app.kubernetes.io/component=worker", "--timeout=2m")
		return err
	}
	_, err := h.kubectl("wait for reference "+role, "-n", namespace, "rollout", "status", name, "--timeout=3m")
	return err
}

func (h *harness) installReferenceTool(name, pkg, pod, path string) error {
	local := filepath.Join(h.temporary, name)
	if _, err := h.run("build reference "+name, "env", "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64", "go", "build", "-mod=readonly", "-trimpath", "-ldflags=-s -w", "-o", local, pkg); err != nil {
		return err
	}
	_, err := h.kubectl("copy reference "+name, "-n", namespace, "cp", local, pod+":"+path)
	return err
}

func (h *harness) seedSearchReference() error {
	if err := h.scaleReferenceRole("worker", 0); err != nil {
		return err
	}
	if err := h.installReferenceTool("scale-seed", "./test/performance/seed", "postgres-0", "/tmp/scale-seed"); err != nil {
		return err
	}
	credentials, err := json.Marshal(map[string]string{"owner": h.secrets.ownerPassword, "api": h.secrets.apiPassword, "worker": h.secrets.workerPassword})
	if err != nil {
		return err
	}
	if _, err := h.kubectlInput("seed governed Search dataset", credentials, "-n", namespace, "exec", "-i", "postgres-0", "--", "/tmp/scale-seed", "5432", "1000", "600", "/tmp/scale-result.json", "minikube"); err != nil {
		raw, _ := h.kubectl("read bounded seed failure stage", "-n", namespace, "exec", "postgres-0", "--", "cat", "/tmp/scale-result.json")
		var detail struct {
			Stage                 string `json:"stage"`
			Code                  string `json:"code"`
			SQLState              string `json:"sqlState"`
			CompletedLocalRecords int    `json:"completedLocalRecords"`
		}
		_ = json.Unmarshal(raw, &detail)
		return fmt.Errorf("seed stage %s (code %s, SQL state %s, %d records): %w", detail.Stage, detail.Code, detail.SQLState, detail.CompletedLocalRecords, err)
	}
	if err := h.scaleReferenceRole("worker", 2); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(h.ctx, time.Minute)
	defer cancel()
	return waitTopology(ctx, func() (bool, error) {
		raw, e := h.drainSQL(ctx, `SELECT NOT EXISTS(SELECT FROM jobs WHERE state IN ('queued','running','waiting')) AND NOT EXISTS(SELECT FROM outbox_events WHERE published_at IS NULL)`)
		return strings.TrimSpace(string(raw)) == "t", e
	})
}

func (h *harness) setupReferenceClient() error {
	lifetime := "3600"
	if h.options.searchSustained || h.options.searchSettings.QualifyReplicas != 0 {
		lifetime = "14400"
	}
	labels := testLabels(referenceClient)
	pod := kubernetesObject{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": referenceClient, "namespace": namespace, "labels": labels}, "spec": map[string]any{
		"serviceAccountName": "fixture", "automountServiceAccountToken": false, "enableServiceLinks": false, "restartPolicy": "Never",
		"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532, "seccompProfile": map[string]string{"type": "RuntimeDefault"}},
		"volumes":         []any{map[string]any{"name": "tools", "emptyDir": map[string]string{"sizeLimit": "64Mi"}}},
		"containers": []any{map[string]any{"name": "client", "image": h.postgres, "imagePullPolicy": "Never", "command": []string{"sleep", lifetime},
			"volumeMounts":    []any{map[string]string{"name": "tools", "mountPath": "/tools"}},
			"resources":       map[string]any{"requests": map[string]string{"cpu": "100m", "memory": "64Mi"}, "limits": map[string]string{"cpu": "1", "memory": "256Mi"}},
			"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []string{"ALL"}}}}}}}
	if err := h.applyObject("create read-only Search client", pod); err != nil {
		return err
	}
	if _, err := h.kubectl("wait for in-cluster reader", "-n", namespace, "wait", "pod/"+referenceClient, "--for=condition=Ready", "--timeout=2m"); err != nil {
		return err
	}
	return h.installReferenceTool("search-reference", "./test/performance", referenceClient, "/tools/search-reference")
}

// The API-reported ready endpoint UIDs must equal the actual serving Pod UIDs.
func referenceEndpoints(raw []byte, pods []podIdentity) bool {
	return readyReferenceEndpoints(raw, pods) == len(pods)
}

// Count healthy members of the selected Pod set. Foreign, repeated or
// terminating endpoints invalidate the sample even during a spike.
func readyReferenceEndpoints(raw []byte, pods []podIdentity) int {
	var list struct {
		Items []struct {
			Endpoints []struct {
				Conditions struct {
					Ready       *bool `json:"ready"`
					Terminating bool  `json:"terminating"`
				} `json:"conditions"`
				TargetRef struct {
					Kind string `json:"kind"`
					UID  string `json:"uid"`
				} `json:"targetRef"`
			} `json:"endpoints"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &list) != nil || len(pods) == 0 {
		return -1
	}
	want := map[string]bool{}
	for _, p := range pods {
		if p.UID == "" {
			return -1
		}
		if _, duplicate := want[p.UID]; duplicate {
			return -1
		}
		want[p.UID] = p.Ready
	}
	ready := 0
	for _, item := range list.Items {
		for _, e := range item.Endpoints {
			podReady, known := want[e.TargetRef.UID]
			if e.Conditions.Ready == nil || e.Conditions.Terminating || e.TargetRef.Kind != "Pod" || !known {
				return -1
			}
			if podReady && *e.Conditions.Ready {
				ready++
			}
			delete(want, e.TargetRef.UID)
		}
	}
	return ready
}

func (h *harness) referencePool(result httpResult) error {
	maxConns, err := searchMetricCount(result.Body, `open_agentic_catalog_postgresql_pool_connections{state="maximum"}`)
	if result.Status != http.StatusOK || err != nil || maxConns != h.options.searchSettings.pool() {
		return errors.New("reference runtime pool differs from the selected maximum")
	}
	return nil
}

func searchMetricCount(body []byte, key string) (int, error) {
	// Catalog emits these samples as decimal integers. Parsing the original
	// text keeps neighboring large values distinct and rejects fractional reads.
	raw, err := fixedMetricValue(body, key)
	if err != nil {
		return 0, err
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("invalid integer counter %s", key)
	}
	return value, nil
}

func (h *harness) referenceCount(base string) (int, error) {
	result, err := h.request(http.MethodGet, base+"/metrics", "", "", "", nil, nil)
	if err != nil || result.Status != http.StatusOK {
		return 0, errors.New("reference API metrics unavailable")
	}
	if err := h.referencePool(result); err != nil {
		return 0, err
	}
	return searchMetricCount(result.Body, searchCounter)
}

type referenceReceipt struct {
	Digest   string `json:"digest"`
	Requests int    `json:"requests"`
}

func (h *harness) readReferencePages(address string) (referenceReceipt, error) {
	var receipt referenceReceipt
	input, err := json.Marshal(map[string]string{"address": address, "reader": h.tokens["reader"], "other": h.tokens["other"]})
	if err != nil {
		return receipt, err
	}
	raw, err := h.kubectlInput("validate Search pages through the API ClusterIP", input, "-n", namespace, "exec", "-i", referenceClient, "--", "/tools/search-reference", "minikube-reference")
	if err != nil {
		return receipt, err
	}
	if json.Unmarshal(raw, &receipt) != nil || len(receipt.Digest) != 64 || receipt.Requests != 55 {
		return receipt, errors.New("incomplete Search client receipt")
	}
	if _, err := hex.DecodeString(receipt.Digest); err != nil {
		return receipt, errors.New("invalid Search page digest")
	}
	return receipt, nil
}

func (h *harness) referenceBatch(address string, pods []podIdentity) (referenceStage, error) {
	n := len(pods)
	stage := referenceStage{APIReplicas: n, ByPod: map[string]int{}}
	ctx, cancel := context.WithTimeout(h.ctx, 30*time.Second)
	defer cancel()
	err := waitTopology(ctx, func() (bool, error) {
		raw, e := h.topologyCommand(ctx, "check Search Service endpoints", nil, "-n", namespace, "get", "endpointslices", "-l", "kubernetes.io/service-name=catalog", "-o", "json")
		return referenceEndpoints(raw, pods), e
	})
	if err != nil {
		return stage, err
	}
	h.recordPlacement(fmt.Sprintf("search-%d-api", n), pods)
	bases := map[string]string{}
	// A failed client batch still emits its stage. Keep starting counters out of its results.
	before := map[string]int{}
	for _, pod := range pods {
		if pod.ImageID != h.report.Images["application"] || pod.Restarts != 0 {
			return stage, errors.New("unexpected API image or restart")
		}
		forwarded, e := h.startPortForward("pod/"+pod.Name, 8080)
		if e != nil {
			return stage, e
		}
		base := "http://" + forwarded
		bases[pod.Name] = base
		// Materialize the labeled search metric on each Pod before taking deltas.
		result, e := h.request(http.MethodPost, base+"/api/v1/catalog/search", h.tokens["reader"], "", "", map[string]int{"limit": 1}, nil)
		if e != nil || result.Status != http.StatusOK {
			return stage, errors.New("reference reader admission failed")
		}
		before[pod.Name], e = h.referenceCount(base)
		if e != nil {
			return stage, e
		}
	}
	receipt, err := h.readReferencePages(address)
	if err != nil {
		return stage, err
	}
	stage.Digest = receipt.Digest
	total := 0
	for pod, base := range bases {
		count, e := h.referenceCount(base)
		if e != nil {
			return stage, e
		}
		delta := count - before[pod]
		if delta < 1 {
			return stage, fmt.Errorf("no Service Search observed on %s", pod)
		}
		stage.ByPod[pod] = delta
		total += delta
	}
	if total != receipt.Requests {
		return stage, fmt.Errorf("reference Service counter delta %d, want %d", total, receipt.Requests)
	}
	// Keep the integrity batch, its independent load preflight and the timed
	// Service requests separately attributable. Calibration stays on loopback.
	timeout, err := h.kubectl("read installed API request deadline", "-n", namespace, "get", "configmap/catalog", "-o", "jsonpath={.data.CATALOG_HTTP_REQUEST_TIMEOUT}")
	if err != nil {
		return stage, err
	}
	apiDeadline, err := time.ParseDuration(strings.TrimSpace(string(timeout)))
	if err != nil || apiDeadline <= 0 || apiDeadline > 58*time.Second {
		return stage, errors.New("invalid installed API request deadline")
	}
	loadInput, err := json.Marshal(map[string]string{"address": address, "reader": h.tokens["reader"], "digest": stage.Digest, "apiDeadline": apiDeadline.String()})
	if err != nil {
		return stage, err
	}
	for pod, base := range bases {
		count, e := h.referenceCount(base)
		if e != nil {
			return stage, e
		}
		before[pod] = count
	}
	raw, err := h.kubectlInput("calibrate arrival driver and exercise Service", loadInput, "-n", namespace, "exec", "-i", referenceClient, "--", "/tools/search-reference", "minikube-load")
	if err != nil {
		return stage, err
	}
	var q arrival.Qualification
	if err = json.Unmarshal(raw, &q); err != nil {
		return stage, errors.New("invalid arrival receipt")
	}
	stage.Load = &q
	stage.LoadByPod = map[string]int{}
	total = 0
	for pod, base := range bases {
		count, e := h.referenceCount(base)
		if e != nil {
			return stage, e
		}
		delta := count - before[pod]
		if delta < 0 {
			return stage, errors.New("per-Pod Search counter reset during load")
		}
		stage.LoadByPod[pod] = delta
		total += delta
	}
	if !q.Passed() || q.APIDeadlineMS != apiDeadline.Milliseconds() || q.ClientDeadlineMS != (apiDeadline+2*time.Second).Milliseconds() {
		return stage, errors.New("arrival driver qualification incomplete; inspect the calibration and Service windows")
	}
	if total != 1+q.Service.Report.Correct+q.Probe.Correct {
		return stage, errors.New("observed Service load counter delta differs from preflight, probe and measured reads")
	}
	return stage, nil
}

func (h *harness) verifySearchReference() error {
	report := h.report.SearchReference
	controllers, err := h.kubectl("verify fixed replica counts", "-n", namespace, "get", "hpa", "-o", "name")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(controllers)) != "" {
		return errors.New("unexpected autoscaler on reference deployment")
	}
	err = h.readSearchSettings(report)
	if err != nil {
		return err
	}

	if err = h.seedSearchReference(); err != nil {
		return err
	}
	if err = h.setupReferenceClient(); err != nil {
		return err
	}
	raw, err := h.kubectl("read owned API Service", "-n", namespace, "get", "svc/catalog", "-o", "json")
	if err != nil {
		return err
	}
	report.Service, err = serviceClusterAddress(raw)
	if err != nil {
		return err
	}
	workers, err := h.pods("worker")
	if err != nil {
		return err
	}
	if len(workers) != 2 {
		return errors.New("expected two reference workers before Search")
	}
	for _, worker := range workers {
		if !worker.Ready || worker.Restarts != 0 || worker.ImageID != h.report.Images["application"] {
			return errors.New("unexpected initial reference worker")
		}
	}
	h.recordPlacement("search-initial-worker", workers)
	var previous []podIdentity
	for i, n := range report.Settings.replicas() {
		if i > 0 {
			if err = h.scaleReferenceRole("api", n); err != nil {
				return err
			}
		}
		pods, e := h.pods("api")
		if e != nil {
			return e
		}
		if len(pods) != n || !referencePodsRetained(previous, pods) {
			return errors.New("unexpected reference API inventory after scaling")
		}
		previous = pods
		stage, e := h.referenceBatch(report.Service, pods)
		report.Stages = append(report.Stages, stage)
		if e != nil {
			return e
		}
		if i > 0 && report.Stages[0].Digest != stage.Digest {
			return errors.New("first Search page changed after scale-up")
		}
	}
	report.Local, report.Indexed, report.Matched, report.PageSize = 900, 100, 994, 20
	h.report.Checks = append(h.report.Checks, "search-reference-governed-and-indexed-inventory", "search-reference-all-service-backends", "search-reference-cross-tenant-exclusion")
	if err := h.referenceSettings(report, previous, workers); err != nil {
		return err
	}
	if h.options.searchSpike {
		return h.verifySpike(report, workers)
	}
	if h.options.searchSustained || report.Settings.QualifyReplicas != 0 {
		return h.verifySustained(report, workers)
	}
	return nil
}

// Scaling adds a Pod without replacing either original serving process.
func referencePodsRetained(before, after []podIdentity) bool {
	for _, p := range before {
		if !slices.ContainsFunc(after, func(q podIdentity) bool { return p.UID != "" && p.UID == q.UID }) {
			return false
		}
	}
	return true
}

func (h *harness) referenceSettings(report *searchReferenceReport, apis, workers []podIdentity) error {
	raw, err := h.kubectl("read node CPU/memory", "get", "nodes", "-o", "jsonpath={.items[0].status.capacity.cpu}/{.items[0].status.capacity.memory}")
	if err != nil {
		return err
	}
	report.NodeCapacity = string(raw)
	raw, err = h.kubectl("read allocatable node CPU/memory", "get", "nodes", "-o", "jsonpath={.items[0].status.allocatable.cpu}/{.items[0].status.allocatable.memory}")
	if err != nil {
		return err
	}
	report.NodeAllocatable = string(raw)
	raw, err = h.run("read Docker node resource limits", h.options.docker, "inspect", "--type", "container", "--format", `{"nanoCpus":{{.HostConfig.NanoCpus}},"cpuPeriod":{{.HostConfig.CpuPeriod}},"cpuQuota":{{.HostConfig.CpuQuota}},"memoryBytes":{{.HostConfig.Memory}}}`, h.profile)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(raw, &report.DriverLimits); err != nil {
		return err
	}

	cores, gib := report.Settings.nodeBudget()
	if report.DriverLimits.NanoCPUs != int64(cores)*1_000_000_000 || report.DriverLimits.MemoryBytes != gib<<30 {
		return fmt.Errorf("owned Search node requires %d CPUs and %d GiB", cores, gib)
	}
	raw, err = h.run("verify kernel-enforced Search node limits", h.options.docker, "exec", h.profile, "cat", "/sys/fs/cgroup/cpu.max", "/sys/fs/cgroup/memory.max")
	if err != nil {
		return err
	}
	cpuMax, memoryMax, ok := strings.Cut(strings.TrimSpace(string(raw)), "\n")
	quota, period, hasPeriod := strings.Cut(cpuMax, " ")
	quotaUS, quotaErr := strconv.ParseInt(quota, 10, 32)
	periodUS, periodErr := strconv.ParseInt(period, 10, 32)
	if !ok || !hasPeriod || quotaErr != nil || periodErr != nil || periodUS <= 0 || quotaUS != int64(cores)*periodUS || memoryMax != strconv.FormatInt(gib<<30, 10) {
		return errors.New("kernel CPU or memory quota differs from the reference node budget")
	}
	report.KernelCPUQuota, report.KernelMemoryMax = cpuMax, memoryMax
	if len(h.report.Nodes) != 1 || !h.report.Nodes[0].Ready || !referencePairPresent(report.NodeCapacity) || !referencePairPresent(report.NodeAllocatable) {
		return errors.New("incomplete reference node capacity")
	}
	raw, err = h.kubectl("read bound database storage", "-n", namespace, "get", "pvc/data-postgres-0", "-o", "jsonpath={.spec.storageClassName}/{.status.capacity.storage}/{.status.phase}")
	if err != nil {
		return err
	}
	volume, bound := strings.CutSuffix(string(raw), "/Bound")
	if !bound || !referencePairPresent(volume) {
		return errors.New("missing bound reference PostgreSQL volume")
	}
	report.Storage = string(raw)
	cpu, mem := report.Settings.limits()
	for role, expected := range map[string]string{"api": "100m/128Mi/1/512Mi", "worker": "100m/128Mi/2/1Gi", "postgres": "100m/256Mi/" + cpu + "/" + mem, "client": "100m/64Mi/1/256Mi"} {
		names := []string{referenceClient}
		switch role {
		case "api", "worker":
			pods, e := h.pods(role)
			if e != nil {
				return e
			}
			initial := workers
			if role == "api" {
				initial = apis
			}
			if !sameUIDs(initial, pods) {
				return fmt.Errorf("reference %s Pods changed during qualification", role)
			}
			h.recordPlacement("search-final-"+role, pods)
			names = nil
			for _, pod := range pods {
				if !pod.Ready || pod.Restarts != 0 || pod.ImageID != h.report.Images["application"] {
					return errors.New("unexpected final runtime identity")
				}
				if role == "worker" {
					address, e := h.startPortForward("pod/"+pod.Name, 9090)
					if e != nil {
						return e
					}
					metrics, e := h.request(http.MethodGet, "http://"+address+"/metrics", "", "", "", nil, nil)
					if e != nil {
						return e
					}
					if e = h.referencePool(metrics); e != nil {
						return e
					}
				}
				names = append(names, pod.Name)
			}
		case "postgres":
			names = []string{"postgres-0"}
		}
		for _, pod := range names {
			raw, e := h.kubectl("record admitted "+role+" resources", "-n", namespace, "get", "pod/"+pod, "-o", "jsonpath={.spec.containers[0].resources.requests.cpu}/{.spec.containers[0].resources.requests.memory}/{.spec.containers[0].resources.limits.cpu}/{.spec.containers[0].resources.limits.memory}")
			if e != nil {
				return e
			}
			if string(raw) != expected {
				return fmt.Errorf("unexpected admitted %s CPU/memory: %s", role, raw)
			}
			report.Resources[role] = string(raw)
		}
	}
	return nil
}

// Kubernetes JSONPath leaves an empty component when a field is missing.
func referencePairPresent(value string) bool {
	a, b, ok := strings.Cut(strings.TrimSpace(value), "/")
	return ok && a != "" && b != "" && !strings.Contains(b, "/")
}

func (r *searchReferenceReport) finishGenerator(runErr, cleanupErr error) {
	r.CleanupPassed = cleanupErr == nil
	want := r.Settings.replicas()
	r.GeneratorVerified = runErr == nil && r.CleanupPassed && len(r.Stages) == len(want)
	for i, s := range r.Stages {
		if i >= len(want) || s.APIReplicas != want[i] || s.Load == nil || !s.Load.Passed() {
			r.GeneratorVerified = false
		}
	}
}
