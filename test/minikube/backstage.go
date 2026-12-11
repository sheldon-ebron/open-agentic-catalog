//go:build minikube

package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jsondoc"
)

const backstageFixture = "test/interoperability/backstage"

var backstageAssertions = []string{
	"anonymous-live-helm-membership-trust-and-native-auth",
	"provider-refuses-untrusted-tls-and-recovers-with-private-ca",
	"stock-browser-titles-owner-description",
	"inactive-candidate-and-private-release-stay-hidden",
	"complete-replacement-updates-adds-removes-at-stable-identity",
	"stock-browser-replacement-and-literal-markdown",
	"visible-keyless-collision-refused",
	"malformed-keeps-last-successful-set",
	"unavailable-keeps-last-successful-set",
	"redirect-keeps-last-successful-set",
	"oversized-keeps-last-successful-set",
	"duplicate-keeps-last-successful-set",
	"missing-registry-keeps-last-successful-set",
	"invalid-registry-keeps-last-successful-set",
	"invalid-resource-keeps-last-successful-set",
	"entry-limit-keeps-last-successful-set",
	"scheduler-cancellation-closes-connection-and-retains-set",
	"scheduled-deadline-closes-connection-and-retains-set",
	"withdrawn-source-retained-on-same-volume-after-restart",
	"registry-only-clears-own-entities",
	"entry-reference-is-imported-without-following-its-url",
	"genuine-published-plugin-replay",
	"keep-policy-retains-provider-entries-across-removal",
	"default-provider-removal-preserves-unrelated-component",
}

type backstageBrowserEvidence struct {
	DetailsChecked   int      `json:"detailsChecked"`
	ExternalRequests *int     `json:"externalRequests"`
	Titles           []string `json:"titles"`
}

type backstageEvidence struct {
	Source                 string                   `json:"source"`
	ImageID                string                   `json:"imageID"`
	Assertions             []string                 `json:"assertions"`
	Browser                backstageBrowserEvidence `json:"browser"`
	BrowserReplacement     backstageBrowserEvidence `json:"browserReplacement"`
	BrowserPlugin          backstageBrowserEvidence `json:"browserPlugin"`
	PluginManifestSHA256   string                   `json:"pluginManifestSha256"`
	PluginManifestRequests struct {
		Reads    int  `json:"reads"`
		Rejected *int `json:"rejected"`
	} `json:"pluginManifestRequests"`
	StalledConnectionMS struct {
		Deadline             int `json:"deadline"`
		ExplicitCancellation int `json:"explicitCancellation"`
	} `json:"stalledConnectionMs"`
}

func decodeBackstageEvidence(raw []byte, origin, imageID string) (backstageEvidence, error) {
	var evidence backstageEvidence
	if err := jsondoc.Decode(raw, &evidence); err != nil {
		return evidence, fmt.Errorf("decode Backstage qualification: %w", err)
	}
	if !slices.Equal(evidence.Assertions, backstageAssertions) {
		return evidence, fmt.Errorf("incomplete or incorrect Backstage assertion inventory: %d reported, %d required", len(evidence.Assertions), len(backstageAssertions))
	}
	if evidence.Source != origin || imageID == "" || !strings.HasSuffix(evidence.ImageID, imageID) {
		return evidence, errors.New("qualification evidence does not match the owned Backstage source and image")
	}
	for _, phase := range []struct {
		name  string
		view  backstageBrowserEvidence
		count int
	}{
		{"initial", evidence.Browser, 3},
		{"replacement", evidence.BrowserReplacement, 3},
		{"Plugin replay", evidence.BrowserPlugin, 1},
	} {
		if phase.view.DetailsChecked != phase.count || len(phase.view.Titles) != phase.count || phase.view.ExternalRequests == nil || *phase.view.ExternalRequests != 0 {
			return evidence, fmt.Errorf("invalid Backstage browser evidence for %s", phase.name)
		}
	}
	digest, err := hex.DecodeString(evidence.PluginManifestSHA256)
	requests := evidence.PluginManifestRequests
	if err != nil || len(digest) != 32 || requests.Reads < 1 || requests.Rejected == nil || *requests.Rejected != 0 {
		return evidence, errors.New("invalid Backstage Plugin replay evidence")
	}
	timings := evidence.StalledConnectionMS
	if timings.ExplicitCancellation <= 0 || timings.Deadline <= timings.ExplicitCancellation {
		return evidence, errors.New("invalid Backstage connection closure evidence")
	}
	return evidence, nil
}

func (h *harness) backstagePython() string {
	return environment("CATALOG_BACKSTAGE_PYTHON", "python3")
}

func (h *harness) buildBackstageImage() error {
	directory := filepath.Join(h.temporary, "backstage-build")
	if _, err := h.run("stage Backstage image and current TypeScript SDK", h.backstagePython(), "-B", backstageFixture+"/stage.py", directory); err != nil {
		return err
	}
	h.backstageImage = "oac-minikube-backstage:" + h.suffix
	if _, err := h.run("build stock Backstage fixture and test provider module", h.options.docker, "build", "--file", filepath.Join(directory, "Containerfile"), "--tag", h.backstageImage, directory); err != nil {
		return err
	}
	image, err := h.run("record Backstage image", h.options.docker, "image", "inspect", "--format", "{{.Id}}", h.backstageImage)
	if err != nil {
		return err
	}
	h.report.Images["backstage"] = strings.TrimSpace(string(image))
	return nil
}

func (h *harness) verifyBackstage(baseURL string) error {
	if err := h.preparePeerFrontend("b"); err != nil {
		return err
	}
	address, err := h.startPortForward("service/peer-b", 8443)
	if err != nil {
		return err
	}
	caPath := filepath.Join(h.temporary, "backstage-ca.pem")
	if err := os.WriteFile(caPath, []byte(h.peerTLS["ca.pem"]), 0600); err != nil {
		return err
	}
	validator, err := h.buildFederationContractValidator()
	if err != nil {
		return err
	}
	manifest := filepath.Join(h.temporary, "backstage-plugin.json")
	if _, err := h.run("capture exact anonymous Catalog Plugin publication", "env", "CATALOG_BACKSTAGE_PLUGIN_CAPTURE="+manifest,
		environment("CATALOG_BACKSTAGE_GO", "go"), "test", "-mod=readonly", "-tags=functional", "./internal/platform/httpserver",
		"-run", "^TestHTTPPluginArchiveContractReplayAndDisclosure$/^capture-Backstage-publication$", "-count=1"); err != nil {
		return err
	}
	input, err := json.Marshal(map[string]any{
		"base": baseURL, "tokens": h.tokens, "host": peerHost("b"),
		"authenticatedHost": "catalog." + h.catalogNamespace() + ".svc.cluster.local",
		"source":            peerOrigin("b"), "frontend": "https://" + address,
		"namespace": h.catalogNamespace(), "profile": h.profile, "kubeconfig": h.kubeconfig,
		"kubectl": h.options.kubectl, "ca": caPath, "pluginManifest": manifest,
		"image": h.backstageImage, "imageID": h.report.Images["backstage"], "validator": validator,
	})
	if err != nil {
		return err
	}
	output, err := h.runWithInput(h.ctx, "qualify Backstage browser and publication lifecycle", input,
		h.backstagePython(), "-B", backstageFixture+"/campaign.py")
	if err != nil {
		return err
	}
	evidence, err := decodeBackstageEvidence(output, peerOrigin("b"), h.report.Images["backstage"])
	if err != nil {
		return err
	}
	h.report.Backstage = &evidence
	h.report.Checks = append(h.report.Checks, "backstage-browser-publication-and-plugin-replay")
	return nil
}
