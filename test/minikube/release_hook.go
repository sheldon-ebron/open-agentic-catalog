//go:build minikube

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strings"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/database"
)

type releaseHook struct {
	JobUID     string                            `json:"jobUid"`
	Pod        string                            `json:"pod"`
	PodUID     string                            `json:"podUid"`
	PodIP      string                            `json:"podIp"`
	ImageID    string                            `json:"imageId"`
	Applied    []database.Migration              `json:"applied"`
	Privileges []database.RuntimePrivilegeReport `json:"runtimePrivileges"`
}

func (h *harness) runObservedReleaseDeployment(values string, install bool, pending []database.Migration) (releaseHook, error) {
	artifact := h.releaseUpgrade.inputs.Candidate
	if install {
		artifact = h.releaseUpgrade.inputs.Released
	}
	var receipt releaseHook
	err := h.migrationBarrier(values, install, func(ctx context.Context) (func() error, error) {
		raw, err := h.drainSQL(ctx, "SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND usename IN ('catalog_api','catalog_worker')")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(raw)) != "0" {
			return nil, errors.New("runtime sessions remained at migration hook")
		}
		job, err := h.kubectl("identify owner migration hook", "-n", namespace, "get", "job/catalog-migrate", "-o", "jsonpath={.metadata.uid}")
		if err != nil {
			return nil, err
		}
		pods, err := h.kubectl("bind hook to its running Pod", "-n", namespace, "get", "pods", "-l", "job-name=catalog-migrate", "-o", "json")
		if err != nil {
			return nil, err
		}
		waiter, err := h.drainSQL(ctx, "SELECT host(a.client_addr) FROM pg_stat_activity a JOIN pg_stat_activity b ON b.pid=ANY(pg_blocking_pids(a.pid)) WHERE a.datname=current_database() AND a.usename='catalog_owner' AND b.application_name='n94-migration-barrier'")
		if err != nil {
			return nil, err
		}
		hook, err := runningReleaseHook(strings.TrimSpace(string(job)), pods, h.releaseUpgrade.image, artifact.ImageID, strings.TrimSpace(string(waiter)))
		if err != nil {
			return nil, err
		}
		// This Pod exists and its owner is waiting on our database lock. Follow
		// its output now; --wait/helm status alone cannot recover deleted logs.
		cmd := exec.CommandContext(ctx, h.options.kubectl, "--kubeconfig", h.kubeconfig, "--context", h.profile, "-n", namespace, "logs", "-f", "pod/"+hook.Pod, "-c", "migrate") // #nosec G204 -- owned kubeconfig, context and observed Pod.
		cmd.Env = h.environment()
		stdout, stderr := &boundedBuffer{limit: maximumCommandOutput}, &boundedBuffer{limit: 4096}
		cmd.Stdout, cmd.Stderr = stdout, stderr
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return func() error {
			if err := cmd.Wait(); err != nil {
				return fmt.Errorf("read owner hook result: %w: %s", err, h.redactDiagnostic(stderr.String()))
			}
			if err := hook.readApply(stdout.bytes, install, pending); err != nil {
				return err
			}
			receipt = hook
			return nil
		}, nil
	})
	return receipt, err
}

func runningReleaseHook(uid string, raw []byte, image, imageID, waitingClient string) (releaseHook, error) {
	type owner struct {
		Kind       string `json:"kind"`
		UID        string `json:"uid"`
		Name       string `json:"name"`
		Controller bool   `json:"controller"`
	}
	var pods struct {
		Items []struct {
			Metadata struct {
				Name     string  `json:"name"`
				UID      string  `json:"uid"`
				Deleting string  `json:"deletionTimestamp"`
				Owners   []owner `json:"ownerReferences"`
			} `json:"metadata"`
			Spec struct {
				ServiceAccountName string `json:"serviceAccountName"`
				Containers         []struct {
					Name  string `json:"name"`
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
			Status struct {
				Phase             string `json:"phase"`
				PodIP             string `json:"podIP"`
				ContainerStatuses []struct {
					Name    string `json:"name"`
					ImageID string `json:"imageID"`
					State   struct {
						Running *struct{} `json:"running"`
					} `json:"state"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if uid == "" || json.Unmarshal(raw, &pods) != nil || len(pods.Items) != 1 {
		return releaseHook{}, errors.New("expected one Pod for the observed migration Job")
	}
	p := pods.Items[0]
	ip, err := netip.ParseAddr(p.Status.PodIP)
	if err != nil || ip.String() != waitingClient || p.Status.Phase != "Running" || p.Metadata.Deleting != "" || len(p.Status.ContainerStatuses) != 1 || p.Status.ContainerStatuses[0].State.Running == nil {
		return releaseHook{}, errors.New("expected the running migration Pod to own the blocked database session")
	}
	owned := slices.ContainsFunc(p.Metadata.Owners, func(o owner) bool {
		return o.Kind == "Job" && o.UID == uid && o.Name == "catalog-migrate" && o.Controller
	})
	if !owned || p.Metadata.Name == "" || p.Metadata.UID == "" || p.Spec.ServiceAccountName != "catalog-migration" || len(p.Spec.Containers) != 1 || p.Spec.Containers[0].Name != "migrate" || p.Spec.Containers[0].Image != image || p.Status.ContainerStatuses[0].Name != "migrate" || p.Status.ContainerStatuses[0].ImageID != imageID {
		return releaseHook{}, errors.New("migration Pod does not belong to the selected Job and admitted backend image")
	}
	return releaseHook{JobUID: uid, Pod: p.Metadata.Name, PodUID: p.Metadata.UID, PodIP: ip.String(), ImageID: imageID}, nil
}

func (h *releaseHook) readApply(raw []byte, install bool, pending []database.Migration) error {
	var result struct {
		Applied           []database.Migration              `json:"applied"`
		RuntimePrivileges []database.RuntimePrivilegeReport `json:"runtimePrivileges"`
	}
	if json.Unmarshal(raw, &result) != nil || len(result.RuntimePrivileges) != 2 {
		return errors.New("actual migration hook returned an incomplete privilege report")
	}
	if install {
		if len(result.Applied) != 55 || !validUpgradePlan(result.Applied, 55) {
			return errors.New("released hook did not apply exactly 55 core migrations")
		}
	} else {
		if len(pending) == 0 || len(result.Applied) != len(pending) {
			return errors.New("candidate hook did not apply the pending migration set")
		}
		for i, m := range pending {
			m.Applied = true
			if m != result.Applied[i] {
				return errors.New("candidate hook applied an unexpected migration")
			}
		}
	}
	for _, role := range []string{"api", "worker"} {
		if !slices.ContainsFunc(result.RuntimePrivileges, func(p database.RuntimePrivilegeReport) bool {
			return p.RuntimeRole == role && p.DatabaseRole == "catalog_"+role && p.Schema == "public" && p.Compliant && p.ManifestVersion > 0 && len(p.Differences) == 0
		}) {
			return fmt.Errorf("actual hook did not reconcile the %s role", role)
		}
	}
	h.Applied, h.Privileges = result.Applied, result.RuntimePrivileges
	return nil
}
