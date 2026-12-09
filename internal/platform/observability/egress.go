package observability

import (
	"bytes"
	"fmt"
)

// ObserveEgressReload records one checked policy replacement, with fixed labels.
func (r *Registry) ObserveEgressReload(webhooks, accepted bool) {
	family, outcome := 0, 0
	if webhooks {
		family = 1
	}
	if accepted {
		outcome = 1
	}
	r.mu.Lock()
	r.egressReloads[family][outcome]++
	r.mu.Unlock()
}

func (r *Registry) writeEgressReloadMetrics(output *bytes.Buffer) {
	r.mu.Lock()
	counts := r.egressReloads
	r.mu.Unlock()
	const name = "open_agentic_catalog_egress_policy_reloads_total"
	writeMetricHeader(output, name, "Completed evaluations of changed or invalid mounted egress policy inputs", "counter")
	for family, familyLabel := range [...]string{"federation", "webhook"} {
		for outcome, outcomeLabel := range [...]string{"rejected", "accepted"} {
			fmt.Fprintf(output, "%s{family=%q,outcome=%q} %d\n", name, familyLabel, outcomeLabel, counts[family][outcome])
		}
	}
}
