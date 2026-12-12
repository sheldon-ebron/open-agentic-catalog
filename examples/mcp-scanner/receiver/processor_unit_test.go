package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Keep the receipt read by the processor separate from the retained work.
// Completion must identify that receipt. Retry must also match its attempt.
type processorStore struct {
	*memoryStore
	key       string
	raw       json.RawMessage
	readErr   error
	retryErr  error
	finishErr error
	full      bool
}

func (s *processorStore) Next(ctx context.Context, at time.Time) (*work, error) {
	pending, err := s.memoryStore.Next(ctx, at)
	if err != nil {
		return nil, err
	}
	item := *pending
	return &item, nil
}

func (s *processorStore) Cached(_ context.Context, key string) (json.RawMessage, error) {
	s.key = key
	return s.raw, s.readErr
}

func (s *processorStore) Finish(ctx context.Context, w *work, o *observation, raw json.RawMessage, at time.Time, code string) error {
	if w == nil || s.pending == nil || w.Event != s.pending.Event {
		return errors.New("completion did not identify the pending receipt")
	}
	if s.full && len(raw) != 0 {
		return errFull
	}
	if s.finishErr != nil {
		return s.finishErr
	}
	return s.memoryStore.Finish(ctx, w, o, raw, at, code)
}

func (s *processorStore) Retry(ctx context.Context, w *work, next time.Time, code string) error {
	if w == nil || s.pending == nil || *w != *s.pending {
		return errors.New("retry did not identify the pending attempt")
	}
	if s.retryErr != nil {
		return s.retryErr
	}
	return s.memoryStore.Retry(ctx, w, next, code)
}

func TestProcessorInboxStopsBeforeAssessment(t *testing.T) {
	for _, tc := range []struct {
		name, failure, outcome string
		setup                  func(*application, *memoryStore)
	}{
		{"empty", "", "", func(_ *application, s *memoryStore) { s.pending = nil }},
		{"unavailable", "inbox_read_failed", "", func(_ *application, s *memoryStore) { s.err = errors.New("storage unavailable") }},
		{"lost ownership", "processor_lock_lost", "", func(a *application, _ *memoryStore) {
			a.guard = func(context.Context) error { return errors.New("lock lost") }
		}},
		{"endpoint test", "", "test_accepted", func(_ *application, s *memoryStore) { s.pending.Event.Action = "webhook.test" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, catalog, collector, scanner := fixtureApplication()
			tc.setup(a, s)
			a.store = &processorStore{memoryStore: s}
			pending := s.pending
			var failureCode string
			if err := a.process(t.Context()); err != nil {
				failureCode = errorCode(err)
			}
			if failureCode != tc.failure || s.code != tc.outcome {
				t.Fatalf("got failure %q and outcome %q, want %q and %q", failureCode, s.code, tc.failure, tc.outcome)
			}
			if catalog.calls != 0 || collector.calls != 0 || scanner.identities != 0 || scanner.scans != 0 ||
				s.retried != 0 || s.last != nil || len(s.lastRaw) != 0 {
				t.Fatal("unexpected assessment, retry or observation")
			}
			if tc.outcome != "" {
				if s.finished != 1 || s.pending != nil {
					t.Fatal("endpoint test did not complete just its own receipt")
				}
			} else if s.finished != 0 || s.pending != pending {
				t.Fatal("unavailable work was completed")
			}
		})
	}
}

func TestProcessorRecordsPermanentAssessmentFailures(t *testing.T) {
	for _, tc := range []struct {
		code               string
		collections, scans int
	}{
		{"scanner_tools_unavailable", 0, 0},
		{"invalid_mcp_tool", 1, 0},
		{"scanner_output_limit", 1, 1},
	} {
		t.Run(tc.code, func(t *testing.T) {
			a, s, catalog, collector, scanner := fixtureApplication()
			a.store = &processorStore{memoryStore: s}
			switch tc.code {
			case "scanner_tools_unavailable":
				scanner.err = failed(tc.code, false)
			case "invalid_mcp_tool":
				collector.err = failed(tc.code, false)
			case "scanner_output_limit":
				collector.after = func() { scanner.err = errScannerOutputLimit }
			}
			event := s.pending.Event
			if err := a.process(t.Context()); err != nil {
				t.Fatal(err)
			}
			if catalog.calls != 1 || scanner.identities != 1 || collector.calls != tc.collections || scanner.scans != tc.scans {
				t.Fatal("assessment advanced past the failing stage")
			}
			if s.pending != nil || s.finished != 1 || s.retried != 0 || s.code != tc.code || len(s.lastRaw) != 0 {
				t.Fatalf("expected one terminal failure for %s, got %d completions and %d retries with outcome %q", tc.code, s.finished, s.retried, s.code)
			}
			o := s.last
			if o == nil || o.State != "failed" || o.Failure != tc.code || o.ScanKey != "" || o.EligibleAt != nil ||
				o.Trigger == nil || *o.Trigger != event || o.AttemptedReleaseID != release {
				t.Fatalf("wrong failure record for %s: outcome=%q observation=%+v", tc.code, s.code, o)
			}
		})
	}
}

func TestProcessorRetriesUnavailableCacheWithoutScanning(t *testing.T) {
	for attempt, delay := range []time.Duration{5 * time.Second, 10 * time.Second} {
		a, s, _, _, scanner := fixtureApplication()
		s.pending.Attempts = attempt
		pending := *s.pending
		a.store = &processorStore{memoryStore: s, readErr: errors.New("cache read failed")}
		if err := a.process(t.Context()); err != nil {
			t.Fatal(err)
		}
		if s.pending == nil || *s.pending != pending || s.finished != 0 || scanner.scans != 0 ||
			s.retried != 1 || s.code != "scan_cache_unavailable" {
			t.Fatal("unavailable cache was treated as a miss or final result")
		}
		if got := s.next.Sub(fixed); got < delay || got >= delay+time.Second {
			t.Fatalf("unexpected retry delay %v after attempt %d", got, attempt+1)
		}
	}
}

func TestProcessorClassifiesCatalogReadFailures(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			a, s, catalog, collector, scanner := fixtureApplication()
			a.store = &processorStore{memoryStore: s}
			pending := *s.pending
			catalog.status = status
			if err := a.process(t.Context()); err != nil {
				t.Fatal(err)
			}
			if catalog.calls != 1 || collector.calls != 0 || scanner.identities != 0 || scanner.scans != 0 ||
				s.code != "catalog_read_failed" || s.last != nil || len(s.lastRaw) != 0 {
				t.Fatal("failed Catalog read triggered assessment or lost its failure code")
			}
			if status == http.StatusTooManyRequests {
				if s.finished != 0 || s.retried != 1 || !s.next.After(fixed) || s.pending == nil || *s.pending != pending {
					t.Fatal("rate limit did not schedule a retry for the pending receipt")
				}
			} else if s.finished != 1 || s.retried != 0 || s.pending != nil {
				t.Fatal("permanent refusal did not finish the receipt")
			}
		})
	}
}

func TestProcessorFailedWriteKeepsReceiptPending(t *testing.T) {
	writeErr := errors.New("receipt write failed")
	for _, tc := range []struct {
		name                string
		status, scans       int
		retryErr, finishErr error
	}{
		{"retry", http.StatusTooManyRequests, 0, writeErr, nil},
		{"completion", http.StatusOK, 1, nil, writeErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, catalog, _, scanner := fixtureApplication()
			a.store = &processorStore{memoryStore: s, retryErr: tc.retryErr, finishErr: tc.finishErr}
			pending := *s.pending
			catalog.status = tc.status
			if err := a.process(t.Context()); !errors.Is(err, writeErr) {
				t.Fatalf("want receipt write error, got %v", err)
			}
			if scanner.scans != tc.scans || s.pending == nil || *s.pending != pending ||
				s.finished != 0 || s.retried != 0 || s.last != nil || len(s.lastRaw) != 0 {
				t.Fatal("failed write changed the pending receipt or committed a result")
			}
		})
	}
}

func TestProcessorKeepsOriginalEvidenceWhenCatalogReferenceChanges(t *testing.T) {
	// Both reads succeed. Only comparing the returned evidence can detect the change.
	changed := recordFixture()
	changed.ListingRevision.Digest = "sha256:" + strings.Repeat("a", 64)
	probe := &scriptedCatalog{record: changed, status: http.StatusOK}
	ref, _, err := readRecord(t.Context(), probe, release, tenant, []mapping{testMapping}, fixed)
	if err != nil || ref.ListingDigest != changed.ListingRevision.Digest {
		t.Fatal("replacement evidence must qualify on its own", err)
	}
	for _, tc := range []struct {
		name  string
		reuse bool
		scans int
	}{
		{"fresh", false, 1},
		{"cached", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, catalog, collector, scanner := fixtureApplication()
			original := catalog.record.ListingRevision.Digest
			s.pending.Event.TransitionDigest = "sha256:" + strings.Repeat("9", 64)
			trigger := s.pending.Event
			catalog.after = func(c *scriptedCatalog) {
				if c.calls == 2 {
					c.record = changed
				}
			}
			captured := captureFixture()
			raw := reportFixture(captured, testIdentity, scannerUnitFinding())
			store := &processorStore{memoryStore: s}
			a.store = store
			if tc.reuse {
				store.raw = bytes.Clone(raw)
			} else {
				a.scanner = processorReportScanner{scanner, bytes.Clone(raw)}
			}
			if err := a.process(t.Context()); err != nil {
				t.Fatal(err)
			}
			if catalog.calls != 2 || catalog.record.ListingRevision.Digest == original || collector.calls != 1 ||
				scanner.scans != tc.scans || s.finished != 1 || s.retried != 0 || s.pending != nil {
				t.Fatal("expected one assessment and a changed successful recheck")
			}
			o := s.last
			if o == nil || o.State != "historical" || o.Failure != "release_or_access_changed" || o.EligibleAt != nil ||
				o.Trigger == nil || *o.Trigger != trigger || o.AttemptedReleaseID != release ||
				o.Catalog == nil || o.Catalog.ListingDigest != original || o.Catalog.ReleaseID != release ||
				o.Capture == nil || o.Capture.Digest != captured.Digest || o.Scanner == nil || *o.Scanner != testIdentity ||
				o.AnalysisReused != tc.reuse || store.key == "" || o.ScanKey != store.key || !bytes.Equal(s.lastRaw, raw) {
				t.Fatal("changed reference lost the original findings or left them eligible")
			}
		})
	}
}

func TestProcessorValidatesCachedFindingsAgainstFreshCapture(t *testing.T) {
	original := captureFixture()
	original.CapturedAt = fixed.Add(-time.Hour)
	finding := reportFixture(original, testIdentity, scannerUnitFinding())
	other := testIdentity
	other.Version += "-next"
	stale := original
	stale.Document = bytes.Replace(original.Document, []byte("Add two integers."), []byte("Sum two numbers."), 1)
	stale.Digest = sha(stale.Document)
	for _, tc := range []struct {
		name  string
		raw   json.RawMessage
		state string
	}{
		{"original analysis", finding, "eligible_at_check"},
		{"access revoked during collection", finding, "historical"},
		{"truncated report", finding[:len(finding)-1], "failed"},
		{"wrong scanner", reportFixture(original, other, scannerUnitFinding()), "failed"},
		{"wrong capture", reportFixture(stale, testIdentity, scannerUnitFinding()), "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, catalog, collector, scanner := fixtureApplication()
			cache := &processorStore{memoryStore: s, raw: bytes.Clone(tc.raw)}
			a.store = cache
			if tc.state == "historical" {
				collector.after = func() { catalog.status = http.StatusForbidden }
			}
			if err := a.process(t.Context()); err != nil {
				t.Fatal(err)
			}
			o := s.last
			if collector.calls != 1 || cache.key == "" || scanner.scans != 0 || s.finished != 1 || s.retried != 0 || o == nil || o.State != tc.state {
				t.Fatal("cache lookup skipped collection, rescanned or misclassified the result")
			}
			if tc.state == "failed" {
				if s.code != "invalid_cached_scan" || o.AnalysisReused || o.EligibleAt != nil || o.ScanKey != "" || len(s.lastRaw) != 0 {
					t.Fatal("invalid cached analysis was retained as a result")
				}
				return
			}
			if catalog.calls != 2 || !o.AnalysisReused || o.Capture == nil || !o.Capture.CapturedAt.Equal(fixed) ||
				o.ScanKey != cache.key || !bytes.Equal(s.lastRaw, finding) {
				t.Fatal("reuse lost the original findings, fresh capture or eligibility check")
			}
			if tc.state == "historical" {
				if o.EligibleAt != nil || o.Failure != "release_or_access_changed" {
					t.Fatal("revoked access must leave only historical evidence")
				}
			} else if o.EligibleAt == nil || !o.EligibleAt.Equal(fixed) || o.Failure != "" {
				t.Fatal("eligibility must reflect the fresh check")
			}
		})
	}
}

type processorReportScanner struct {
	*fakeScanner
	report json.RawMessage
}

func (s processorReportScanner) Scan(context.Context, capture, scannerIdentity) (json.RawMessage, error) {
	s.scans++
	return s.report, nil
}

func TestProcessorKeepsIncompleteAnalysisOutOfReusableCache(t *testing.T) {
	a, s, catalog, _, scanner := fixtureApplication()
	c, prior, _, _ := scannerUnitReport(t, "failed")
	cache := &processorStore{memoryStore: s, raw: fixtureJSON(prior)}
	a.store = cache
	// A partial analyzer result is possible even for a complete capture.
	_, current, _, code := scannerUnitReport(t, "partial")
	current["capture"] = prior["capture"]
	raw := fixtureJSON(current)
	if err := validateScan(raw, c, testIdentity, code); err != nil {
		t.Fatal("invalid partial report fixture", err)
	}
	a.scanner = processorReportScanner{scanner, bytes.Clone(raw)}
	if err := a.process(t.Context()); err != nil {
		t.Fatal(err)
	}
	o := s.last
	if scanner.scans != 1 || catalog.calls != 2 || o == nil || o.AnalysisReused || o.State != "partial" ||
		cache.key == "" || o.ScanKey == "" || o.ScanKey == cache.key || !bytes.Equal(s.lastRaw, raw) {
		t.Fatal("failed analysis reused or partial result stored as reusable")
	}
}

func TestProcessorRecordsCapacityFailureWithoutReport(t *testing.T) {
	a, s, _, _, scanner := fixtureApplication()
	a.store = &processorStore{memoryStore: s, full: true}
	event := s.pending.Event
	if err := a.process(t.Context()); err != nil {
		t.Fatal(err)
	}
	o := s.last
	if scanner.scans != 1 || s.retried != 0 || s.pending != nil || s.finished != 1 || s.code != "receiver_report_capacity" ||
		len(s.lastRaw) != 0 || o == nil || o.Trigger == nil || *o.Trigger != event || o.AttemptedReleaseID != release ||
		o.State != "failed" || o.Failure != s.code || o.ScanKey != "" {
		t.Fatal("capacity refusal failed to record the attempted receipt without a scan reference")
	}
}
