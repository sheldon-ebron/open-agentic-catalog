//go:build minikube

package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"go.yaml.in/yaml/v4"
)

type releaseService struct {
	Revision         int           `json:"revision"`
	Pods             []podIdentity `json:"pods"`
	APIInstance      string        `json:"apiInstance"`
	WorkerInstance   string        `json:"workerInstance"`
	VolumeUID        string        `json:"volumeUid"`
	ARDProfile       string        `json:"ardProfile"`
	AICatalogProfile string        `json:"aiCatalogProfile"`
}

func (h *harness) releaseRollout(input upgradeArtifact, image string, revision int) ([]podIdentity, error) {
	meta, err := h.helm("read selected chart package metadata", "show", "chart", input.Chart)
	if err != nil {
		return nil, err
	}
	var chart struct{ Name, Version string }
	if yaml.Unmarshal(meta, &chart) != nil || chart.Name != "open-agentic-catalog" || chart.Version == "" {
		return nil, errors.New("invalid selected chart metadata")
	}
	raw, err := h.helm("verify deployed Helm revision", "history", releaseName, "--namespace", namespace, "--output", "json")
	if err != nil {
		return nil, err
	}
	var history []struct {
		Revision int    `json:"revision"`
		Status   string `json:"status"`
		Chart    string `json:"chart"`
	}
	if json.Unmarshal(raw, &history) != nil || len(history) != revision {
		return nil, errors.New("unexpected Helm release history")
	}
	row := history[revision-1]
	if row.Revision != revision || row.Status != "deployed" || row.Chart != chart.Name+"-"+chart.Version {
		return nil, errors.New("selected chart did not produce a deployed Helm revision")
	}
	h.releaseUpgrade.report[fmt.Sprintf("revision%dChart", revision)] = row.Chart
	var selected []podIdentity
	for _, role := range []string{"api", "worker"} {
		counts, err := h.kubectl("check requested and ready "+role+" replicas", "-n", namespace, "get", "deployment/catalog-"+role, "-o", "jsonpath={.spec.replicas},{.status.readyReplicas},{.status.updatedReplicas}")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(counts)) != "1,1,1" {
			return nil, fmt.Errorf("expected one requested, ready and updated %s replica", role)
		}
		pods, err := h.pods(role)
		if err != nil {
			return nil, err
		}
		if len(pods) != 1 || !pods[0].Ready || pods[0].UID == "" || pods[0].Image != image || pods[0].ImageID != input.ImageID || pods[0].ServiceAccount != "catalog-"+role {
			return nil, fmt.Errorf("expected one ready %s with the selected image and identity", role)
		}
		selected = append(selected, pods[0])
	}
	return selected, nil
}

func (h *harness) releaseEndpoint(input upgradeArtifact, image string, revision int) (string, releaseService, error) {
	service := releaseService{Revision: revision}
	pods, err := h.releaseRollout(input, image, revision)
	if err != nil {
		return "", service, err
	}
	service.Pods = pods
	volume, err := h.kubectl("identify retained PostgreSQL volume", "-n", namespace, "get", "pvc/data-postgres-0", "-o", "jsonpath={.metadata.uid}")
	if err != nil {
		return "", service, err
	}
	service.VolumeUID = strings.TrimSpace(string(volume))
	if service.VolumeUID == "" {
		return "", service, errors.New("missing database volume UID")
	}
	address, err := h.startPortForward("service/catalog", 8080)
	if err != nil {
		return "", service, err
	}
	base := "http://" + address
	if err := h.waitHTTP(base + "/readyz"); err != nil {
		return "", service, err
	}
	expected := map[string]string{"version": input.Version, "commit": input.Commit, "sourceState": input.SourceState}
	if err := h.verifyServedBuild(base, expected); err != nil {
		return "", service, err
	}
	contract, err := h.request(http.MethodGet, base+"/openapi/control-v1.yaml", "", "", "", nil, nil)
	if err != nil {
		return "", service, err
	}
	if contract.Status != http.StatusOK || fmt.Sprintf("%x", sha256.Sum256(contract.Body)) != input.OpenapiSha256 {
		return "", service, errors.New("server returned a different contract from its admitted build")
	}
	worker, err := h.startPortForward("pod/"+pods[1].Name, 9090)
	if err != nil {
		return "", service, err
	}
	for _, side := range []struct{ role, url, token string }{{"api", base + "/api/v1/service-information", h.tokens["admin"]}, {"worker", "http://" + worker + "/status", ""}} {
		result, err := h.request(http.MethodGet, side.url, side.token, "", "", nil, nil)
		if err != nil {
			return "", service, err
		}
		var value map[string]any
		if result.Status != http.StatusOK || json.Unmarshal(result.Body, &value) != nil || value["role"] != side.role || !matchesManagedFields(value, expected) {
			return "", service, fmt.Errorf("wrong %s served build or role (HTTP %d)", side.role, result.Status)
		}
		id, ok := value["instanceId"].(string)
		if !ok || id == "" {
			return "", service, errors.New("missing process instance ID")
		}
		if side.role == "api" {
			service.APIInstance = id
			service.ARDProfile, _ = value["ardProfile"].(string)
			service.AICatalogProfile, _ = value["aiCatalogProfile"].(string)
		} else {
			if value["ready"] != true {
				return "", service, errors.New("candidate worker is unready")
			}
			service.WorkerInstance = id
		}
	}
	if service.ARDProfile == "" || service.AICatalogProfile == "" || service.APIInstance == service.WorkerInstance {
		return "", service, errors.New("incomplete release profiles or ambiguous execution identities")
	}
	return base, service, nil
}
