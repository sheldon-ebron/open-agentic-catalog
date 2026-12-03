//go:build minikube && functional

package main

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestReferenceAndTimedSearchRequireUsablePodCounters(t *testing.T) {
	for _, tc := range []struct {
		name, success, pool string
		status, want        int
	}{
		{"valid", "42", "8", 200, 42},
		{"largest representable counter", strconv.Itoa(math.MaxInt), "8", 200, math.MaxInt},
		{"fractional requests", "42.5", "8", 200, -1},
		{"fraction lost to float rounding", "42.0000000000000001", "8", 200, -1},
		{"outside integer range", "18446744073709551616", "8", 200, -1},
		{"different pool budget", "42", "4", 200, -1},
		{"fractional pool budget", "42", "8.0000000000000001", 200, -1},
		{"unavailable scrape", "42", "8", 503, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/metrics" || r.Header.Get("Authorization") != "" {
					t.Errorf("unexpected scrape request %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				const metrics = `open_agentic_catalog_postgresql_pool_connections{state="maximum"} %s
%s %s
open_agentic_catalog_postgresql_pool_empty_acquire_seconds_total 1.25
open_agentic_catalog_postgresql_pool_acquire_canceled_total 3
`
				if _, err := fmt.Fprintf(w, metrics, tc.pool, searchCounter, tc.success); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(peer.Close)
			h := harness{ctx: t.Context()}
			count, refErr := h.referenceCount(peer.URL)
			timed, timedErr := h.searchPodMetrics(peer.URL)
			if tc.want >= 0 {
				if refErr != nil || timedErr != nil || count != tc.want || timed != (podSearchMetrics{Success: tc.want, Wait: 1.25, Canceled: 3}) {
					t.Fatalf("reference=%d (%v), timed=%+v (%v)", count, refErr, timed, timedErr)
				}
			} else if refErr == nil || timedErr == nil {
				t.Fatalf("unusable scrape credited: reference=%d (%v), timed=%+v (%v)", count, refErr, timed, timedErr)
			}
		})
	}
}
