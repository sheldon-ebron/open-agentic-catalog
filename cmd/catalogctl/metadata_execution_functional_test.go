//go:build functional

// Metadata recovery functional tests own their API, command processes and disposable workflow data.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/identity"
)

// TestMetadataCLIApplyResumeRealAPI proves committed response loss, original-command replay and exact retained-result reads.
func TestMetadataCLIApplyResumeRealAPI(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	binary := buildCatalogctlProcessBinary(t, ctx)
	runtime, backend, archive, _, _ := configuredDemoRuntime(t)
	seed, err := executeExpandedDemo(ctx, backend.URL, filepath.Join(canonicalTempDir(t), "seed.json"), archive, false)
	if err != nil {
		t.Fatal(err)
	}
	contributor, err := runtime.Authenticator.Authenticate(ctx, "local-contributor")
	if err != nil {
		t.Fatal(err)
	}
	author := identity.WithActor(ctx, contributor)
	token := clientSkillToken(t, "local-contributor")
	read := func(path string, target any) {
		t.Helper()
		response, err := requestRemote(ctx, remoteOptions{baseURL: backend.URL, tokenFile: token, timeout: 20 * time.Second, path: path, maxResponseBytes: metadataMaxResponseBytes})
		if err != nil || json.Unmarshal(response.Data, target) != nil {
			t.Fatal("owned read", path, err)
		}
	}
	listings := []catalog.CatalogListing{}
	inputs := []catalog.CreateListingRevisionInput{}
	seen := map[string]bool{}
	for _, item := range seed.Items {
		if item.ListingID == "" || seen[item.ListingID] {
			continue
		}
		seen[item.ListingID] = true
		var listing catalog.CatalogListing
		read("/api/v1/catalog-listings/"+item.ListingID, &listing)
		if len(listings) > 0 && listing.NamespaceID != listings[0].NamespaceID {
			continue
		}
		var revision catalog.ListingRevision
		read("/api/v1/listing-revisions/"+listing.CandidateRevisionID, &revision)
		i := len(listings)
		input := catalog.CreateListingRevisionInput{VersionRevisionID: revision.VersionRevisionID, DisplayName: "EXECUTION_PRIVATE_SENTINEL", Description: "Preserve this metadata", Tags: [][]string{{"agent"}, {"orders", "tooling"}, {"orders", "skill"}}[i], Categories: [][]string{{"support"}, {"integration"}, {"operations"}}[i], PublisherID: revision.PublisherID, Visibility: catalog.VisibilityTenant, Extensions: map[string]any{"test": json.Number("9007199254740993"), "decimal": json.Number("1.2300e-9")}}
		listing, _, err = runtime.Catalog.CreateListingRevision(author, listing.ID, input, listing.Revision)
		if err != nil {
			t.Fatal(err)
		}
		listings = append(listings, listing)
		inputs = append(inputs, input)
		if len(listings) == 3 {
			break
		}
	}
	if len(listings) != 3 {
		t.Fatal("missing A/B/C")
	}
	var mu sync.Mutex
	var requests atomic.Int64
	var blockAfterPosts int
	var signalReady chan struct{}
	drop := true
	dropAtPost := 0
	posts := []string{}
	bodies := [][]byte{}
	ifMatches := []string{}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		mu.Lock()
		pause := signalReady != nil && len(posts) == blockAfterPosts && r.Method == http.MethodGet
		ready := signalReady
		if pause {
			signalReady = nil
		}
		mu.Unlock()
		if pause {
			close(ready)
			<-r.Context().Done()
			return
		}
		request := r.Clone(r.Context())
		request.URL.Scheme = "http"
		request.URL.Host = strings.TrimPrefix(backend.URL, "http://")
		request.Host = request.URL.Host
		request.RequestURI = ""
		mutation := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/revisions")
		if mutation {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
			mu.Lock()
			posts = append(posts, r.Header.Get("Idempotency-Key"))
			bodies = append(bodies, body)
			ifMatches = append(ifMatches, r.Header.Get("If-Match"))
			mu.Unlock()
		}
		response, err := backend.Client().Do(request) // #nosec G704 -- Fixed owned loopback backend, never a response-selected origin.
		if err != nil {
			t.Error(err)
			http.Error(w, "owned backend", http.StatusBadGateway)
			return
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		lose := mutation && (drop || dropAtPost > 0 && len(posts) == dropAtPost) && response.StatusCode == http.StatusCreated
		if lose {
			drop = false
			dropAtPost = 0
		}
		mu.Unlock()
		if lose {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("owned HTTP fixture cannot drop a response")
				return
			}
			connection, _, err := hijacker.Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = connection.Close()
			return
		}
		for name, values := range response.Header {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(body)
	}))
	defer proxy.Close()
	run := func(success bool, origin, credentials string, args ...string) []byte {
		t.Helper()
		all := append([]string{"metadata"}, args...)
		all = append(all, "--base-url", origin, "--token-file", credentials)
		command := exec.CommandContext(ctx, binary, all...) // #nosec G204,G702 -- Owned CLI, API fixture and private workflow paths.
		command.Env = catalogctlProcessEnvironment(t)
		var stdout, stderr bytes.Buffer
		command.Stdout = &stdout
		command.Stderr = &stderr
		err := command.Run()
		if (err == nil) != success || success && stderr.Len() != 0 || strings.Contains(stdout.String(), "EXECUTION_PRIVATE_SENTINEL") || strings.Contains(stderr.String(), "EXECUTION_PRIVATE_SENTINEL") {
			t.Fatalf("CLI err=%v stdout=%s stderr=%s", err, &stdout, &stderr)
		}
		return stdout.Bytes()
	}
	dir := canonicalTempDir(t)
	planPath := filepath.Join(dir, "plans", "plan.json")
	statePath := filepath.Join(dir, "receipts", "state.json")
	args := make([]string, 0, 7+2*len(listings))
	args = append(args, "preview", "--plan-file", planPath, "--add-tag", "orders", "--add-category", "operations")
	for _, l := range listings {
		args = append(args, "--listing-id", l.ID)
	}
	run(true, proxy.URL, token, args...)
	decodeReport := func(raw []byte) metadataExecutionReport {
		t.Helper()
		var report metadataExecutionReport
		if json.Unmarshal(raw, &report) != nil || len(report.Items) != 3 {
			t.Fatal("invalid execution report", string(raw))
		}
		return report
	}
	report := decodeReport(run(false, proxy.URL, token, "apply", "--plan-file", planPath, "--state-file", statePath))
	if report.Disposition != "uncertain" || report.Items[0].Disposition != "uncertain" || report.Items[1].Disposition != "not_processed" {
		t.Fatal(report)
	}
	raw, err := os.ReadFile(statePath) // #nosec G304 -- Invocation-owned private receipt.
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := decodeMetadataReceiptEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	first := envelope.Receipt.Commands[0]
	if first.State != "uncertain" || envelope.Receipt.Commands[1].State != "ready" {
		t.Fatal(envelope.Receipt)
	}
	var committed catalog.CatalogListing
	read("/api/v1/catalog-listings/"+listings[0].ID, &committed)
	if committed.Revision != listings[0].Revision+1 {
		t.Fatal("first POST did not commit before response loss")
	}
	// Current origin/identity refusal must preserve the old uncertainty and send nothing.
	report = decodeReport(run(false, backend.URL, token, "resume", "--state-file", statePath))
	if report.Disposition != "uncertain" {
		t.Fatal(report)
	}
	other := clientSkillToken(t, "local-admin")
	report = decodeReport(run(false, proxy.URL, other, "resume", "--state-file", statePath))
	if report.Disposition != "uncertain" {
		t.Fatal(report)
	}
	mu.Lock()
	count := len(posts)
	mu.Unlock()
	if count != 1 {
		t.Fatal("refused recovery sent a command", count)
	}
	beforeResume := requests.Load()
	report = decodeReport(run(true, proxy.URL, token, "resume", "--state-file", statePath))
	if report.Disposition != "complete" || report.Summary.Counts["complete"] != 2 || report.Summary.Counts["no_op"] != 1 {
		t.Fatal(report)
	}
	if requests.Load() <= beforeResume {
		t.Fatal("valid resume did not exercise the API request counter")
	}
	mu.Lock()
	if len(posts) != 3 || posts[0] != posts[1] || posts[1] == posts[2] || !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatal("original replay binding lost", posts)
	}
	mu.Unlock()
	raw, err = os.ReadFile(statePath) // #nosec G304 -- Invocation-owned private receipt.
	if err != nil {
		t.Fatal(err)
	}
	envelope, err = decodeMetadataReceiptEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !envelope.Receipt.Commands[0].FirstAttempt.Equal(first.FirstAttempt) || envelope.Receipt.Commands[0].IfMatch != first.IfMatch {
		t.Fatal("original time or ETag reset")
	}
	reviewedPlan, err := readMetadataPlanFile(planPath)
	if err != nil {
		t.Fatal(err)
	}
	var base metadataBase
	for _, item := range reviewedPlan.Plan.Items {
		if item.ListingID == first.ListingID {
			base = item.Base
			break
		}
	}
	if base.ListingETag == "" {
		t.Fatal("acknowledged command is missing its reviewed base")
	}
	// Keep the envelope valid so resume must reject the acknowledgement before any API request.
	for _, fault := range []string{"non-successor", "reused-base-candidate"} {
		t.Run("resume_rejects_"+fault, func(t *testing.T) {
			malformed, err := decodeMetadataReceiptEnvelope(raw)
			if err != nil {
				t.Fatal(err)
			}
			ack := malformed.Receipt.Commands[0].Ack
			if fault == "non-successor" {
				ack.ListingETag = base.ListingETag
			} else {
				ack.ListingRevisionID = base.CandidateRevisionID
			}
			payload, err := json.Marshal(malformed.Receipt)
			if err != nil {
				t.Fatal(err)
			}
			malformed.Digest = importDigest(payload)
			encoded, err := json.Marshal(malformed)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeMetadataReceiptEnvelope(encoded); err != nil {
				t.Fatal("malformed acknowledgement must retain a valid envelope", err)
			}
			invalidState := filepath.Join(filepath.Dir(statePath), "invalid-ack-"+fault+".json")
			if err := os.WriteFile(invalidState, encoded, 0600); err != nil {
				t.Fatal(err)
			}
			before := requests.Load()
			command := exec.CommandContext(ctx, binary, "metadata", "resume", "--state-file", invalidState, "--base-url", proxy.URL, "--token-file", token) // #nosec G204,G702 -- Owned CLI, API and malformed workflow fixture.
			command.Env = catalogctlProcessEnvironment(t)
			output, err := command.CombinedOutput()
			if delta := requests.Load() - before; delta != 0 {
				t.Fatalf("resume sent %d API requests before rejecting the saved acknowledgement", delta)
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || !bytes.Contains(output, []byte("metadata: invalid receipt or frozen-plan binding")) {
				t.Fatalf("resume did not reject the saved acknowledgement: err=%v output=%s", err, output)
			}
			after, err := os.ReadFile(invalidState) // #nosec G304 -- Invocation-owned malformed receipt.
			if err != nil || !bytes.Equal(after, encoded) {
				t.Fatal("resume changed the rejected receipt", err)
			}
		})
	}
	// Advance A independently: resume must read its retained acknowledgement, never demand the old candidate.
	read("/api/v1/catalog-listings/"+listings[0].ID, &committed)
	later := inputs[0]
	later.Description = "Later independently authored candidate"
	if _, _, err = runtime.Catalog.CreateListingRevision(author, committed.ID, later, committed.Revision); err != nil {
		t.Fatal(err)
	}
	report = decodeReport(run(true, proxy.URL, token, "resume", "--state-file", statePath))
	if report.Items[0].ListingRevisionID != envelope.Receipt.Commands[0].Ack.ListingRevisionID {
		t.Fatal("required current candidate instead of exact retained result")
	}
	mu.Lock()
	count = len(posts)
	mu.Unlock()
	if count != 3 {
		t.Fatal("acknowledged work resent")
	}
	// A separate stale plan is refused without allocating another POST or silently rebasing.
	stalePath := filepath.Join(dir, "plans", "stale.json")
	run(true, proxy.URL, token, "preview", "--plan-file", stalePath, "--listing-id", committed.ID, "--add-tag", "fresh-term")
	read("/api/v1/catalog-listings/"+committed.ID, &committed)
	later.Description = "Invalidate frozen base"
	if _, _, err = runtime.Catalog.CreateListingRevision(author, committed.ID, later, committed.Revision); err != nil {
		t.Fatal(err)
	}
	staleState := filepath.Join(dir, "receipts", "stale.json")
	var stale metadataExecutionReport
	if json.Unmarshal(run(false, proxy.URL, token, "apply", "--plan-file", stalePath, "--state-file", staleState), &stale) != nil || stale.Disposition != "stopped" || stale.Items[0].Disposition != "refused" {
		t.Fatal(stale)
	}
	mu.Lock()
	count = len(posts)
	mu.Unlock()
	if count != 3 {
		t.Fatal("stale plan mutated")
	}
	// A closed stdout pipe must report the failure and preserve the acknowledgement.
	outputPlan := filepath.Join(dir, "plans", "output.json")
	outputState := filepath.Join(dir, "receipts", "output.json")
	run(true, proxy.URL, token, "preview", "--plan-file", outputPlan, "--listing-id", committed.ID, "--add-tag", "output-proof")
	outputReader, outputWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outputWriter.Close() }()
	if err := outputReader.Close(); err != nil {
		t.Fatal(err)
	}
	outputCommand := exec.CommandContext(ctx, binary, "metadata", "apply", "--base-url", proxy.URL, "--token-file", token, "--plan-file", outputPlan, "--state-file", outputState) // #nosec G204,G702 -- Owned CLI, API fixture and private workflow paths.
	outputCommand.Env = catalogctlProcessEnvironment(t)
	var outputDiagnostic bytes.Buffer
	outputCommand.Stdout, outputCommand.Stderr = outputWriter, &outputDiagnostic
	err = outputCommand.Run()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 1 ||
		!strings.Contains(outputDiagnostic.String(), "cannot write execution report; preserve the original receipt") ||
		strings.Contains(outputDiagnostic.String(), "EXECUTION_PRIVATE_SENTINEL") {
		t.Fatalf("closed stdout: exit=%v diagnostic=%q", err, outputDiagnostic.String())
	}
	raw, err = os.ReadFile(outputState) // #nosec G304 -- Invocation-owned private receipt.
	if err != nil {
		t.Fatal(err)
	}
	outputReceipt, err := decodeMetadataReceiptEnvelope(raw)
	if err != nil || outputReceipt.Receipt.Commands[0].State != "acknowledged" {
		t.Fatal("output failure erased recovery evidence", err)
	}
	run(true, proxy.URL, token, "resume", "--state-file", outputState)
	mu.Lock()
	count = len(posts)
	mu.Unlock()
	if count != 4 {
		t.Fatal("output failure replayed an acknowledged mutation", count)
	}

	// Interrupt after A is durable and while B's read-only preflight is active.
	signalPlan := filepath.Join(dir, "plans", "signal.json")
	signalState := filepath.Join(dir, "receipts", "signal.json")
	args = make([]string, 0, 5+2*len(listings))
	args = append(args, "preview", "--plan-file", signalPlan, "--add-tag", "signal-proof")
	for _, listing := range listings {
		args = append(args, "--listing-id", listing.ID)
	}
	run(true, proxy.URL, token, args...)
	reached := make(chan struct{})
	mu.Lock()
	blockAfterPosts = len(posts) + 1
	signalReady = reached
	mu.Unlock()
	signalCtx, stopSignal := context.WithCancel(ctx)
	defer stopSignal()
	interrupted := exec.CommandContext(signalCtx, binary, "metadata", "apply", "--base-url", proxy.URL, "--token-file", token, "--plan-file", signalPlan, "--state-file", signalState) // #nosec G204,G702 -- Invocation-owned CLI process and disposable API inputs.
	interrupted.Env = catalogctlProcessEnvironment(t)
	var interruptedOut, interruptedErr bytes.Buffer
	interrupted.Stdout, interrupted.Stderr = &interruptedOut, &interruptedErr
	if err := interrupted.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatal("B preflight not reached", ctx.Err())
	}
	if err := interrupted.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := interrupted.Wait(); err == nil {
		t.Fatal("cancelled command exited successfully")
	}
	report = decodeReport(interruptedOut.Bytes())
	if report.Disposition != "stopped" || report.Items[0].Disposition != "complete" || report.Items[1].Disposition != "refused" || report.Items[2].Disposition != "not_processed" || report.Stop.ReasonCode != "CANCELLED" || report.Stop.ListingID != listings[1].ID {
		t.Fatal(report, interruptedErr.String())
	}
	if strings.Contains(interruptedOut.String(), "EXECUTION_PRIVATE_SENTINEL") || strings.Contains(interruptedErr.String(), "EXECUTION_PRIVATE_SENTINEL") {
		t.Fatal("private metadata leaked on signal")
	}
	raw, err = os.ReadFile(signalState) // #nosec G304 -- Invocation-owned private receipt.
	if err != nil {
		t.Fatal(err)
	}
	signalReceipt, err := decodeMetadataReceiptEnvelope(raw)
	if err != nil || signalReceipt.Receipt.Commands[0].State != "acknowledged" || signalReceipt.Receipt.Commands[1].State != "ready" {
		t.Fatal("signal lost durable prefix", err)
	}
	run(true, proxy.URL, token, "resume", "--state-file", signalState)
	mu.Lock()
	count = len(posts)
	mu.Unlock()
	if count != 7 {
		t.Fatal("cancellation repeated the durable prefix", count)
	}

	// The unchanged full Listing request must retain ordinary relationship validation.
	target, err := runtime.Catalog.CreateResource(author, catalog.CreateResourceInput{NamespaceID: listings[0].NamespaceID, CanonicalIdentifier: "https://example.com/metadata-owned-target", Kind: catalog.KindAgent})
	if err != nil {
		t.Fatal(err)
	}
	read("/api/v1/catalog-listings/"+listings[0].ID, &committed)
	related := inputs[0]
	related.Relationships = []catalog.Relationship{{Type: "recommended_with", TargetIdentifier: target.CanonicalIdentifier}}
	if _, _, err = runtime.Catalog.CreateListingRevision(author, committed.ID, related, committed.Revision); err != nil {
		t.Fatal(err)
	}
	invalidPlan := filepath.Join(dir, "plans", "relationship.json")
	invalidState := filepath.Join(dir, "receipts", "relationship.json")
	run(true, proxy.URL, token, "preview", "--plan-file", invalidPlan, "--listing-id", committed.ID, "--add-tag", "preserved-reference-proof")
	if err = runtime.Catalog.DeleteResource(author, target.ID, "Invalidate owned relationship target", target.Revision); err != nil {
		t.Fatal(err)
	}
	var invalid metadataExecutionReport
	if json.Unmarshal(run(false, proxy.URL, token, "apply", "--plan-file", invalidPlan, "--state-file", invalidState), &invalid) != nil || invalid.Disposition != "stopped" || invalid.Items[0].Disposition != "failed" {
		t.Fatal("preserved relationship was silently repaired or accepted", invalid)
	}
	run(false, proxy.URL, token, "resume", "--state-file", invalidState)
	mu.Lock()
	count = len(posts)
	mu.Unlock()
	if count != 8 {
		t.Fatal("failed full Listing command automatically retried", count)
	}
	// Prepare a separate valid owned candidate for the final permission-loss scenario.
	read("/api/v1/catalog-listings/"+listings[0].ID, &committed)
	repaired := inputs[0]
	repaired.Description = "Separate valid candidate for permission recovery"
	if _, _, err = runtime.Catalog.CreateListingRevision(author, committed.ID, repaired, committed.Revision); err != nil {
		t.Fatal(err)
	}

	// Couple an acknowledged A, a committed-but-lost B and an unvisited no-op C.
	const prefixTag = "audit-prefix-proof"
	var prefixA, prefixB, prefixC catalog.CatalogListing
	read("/api/v1/catalog-listings/"+listings[0].ID, &prefixA)
	read("/api/v1/catalog-listings/"+listings[1].ID, &prefixB)
	read("/api/v1/catalog-listings/"+listings[2].ID, &prefixC)
	noOpInput := inputs[2]
	noOpInput.Tags = append(append([]string{}, inputs[2].Tags...), prefixTag)
	if _, _, err = runtime.Catalog.CreateListingRevision(author, prefixC.ID, noOpInput, prefixC.Revision); err != nil {
		t.Fatal(err)
	}
	prefixPlan := filepath.Join(dir, "plans", "prefix.json")
	prefixState := filepath.Join(dir, "receipts", "prefix.json")
	args = make([]string, 0, 5+2*len(listings))
	args = append(args, "preview", "--plan-file", prefixPlan, "--add-tag", prefixTag)
	for _, listing := range listings {
		args = append(args, "--listing-id", listing.ID)
	}
	run(true, proxy.URL, token, args...)
	mu.Lock()
	prefixStart := len(posts)
	dropAtPost = prefixStart + 2
	mu.Unlock()
	report = decodeReport(run(false, proxy.URL, token, "apply", "--plan-file", prefixPlan, "--state-file", prefixState))
	if report.Disposition != "uncertain" || report.Items[0].Disposition != "complete" || report.Items[1].Disposition != "uncertain" || report.Items[2].Disposition != "not_processed" || report.Summary.Counts["complete"] != 1 || report.Summary.Counts["uncertain"] != 1 || report.Summary.Counts["no_op"] != 0 || report.Summary.Counts["not_processed"] != 1 {
		t.Fatal("incorrect coupled partial report", report)
	}
	prefixRaw, err := os.ReadFile(prefixState) // #nosec G304 -- Invocation-owned original progress for the partial-commit fixture.
	if err != nil {
		t.Fatal(err)
	}
	prefixReceipt, err := decodeMetadataReceiptEnvelope(prefixRaw)
	if err != nil || len(prefixReceipt.Receipt.Commands) != 2 || prefixReceipt.Receipt.Commands[0].State != "acknowledged" || prefixReceipt.Receipt.Commands[1].State != "uncertain" {
		t.Fatal("partial receipt lost its in-order evidence", err)
	}
	prefixOriginal := prefixReceipt.Receipt.Commands[1]
	var afterPrefixA, afterPrefixB catalog.CatalogListing
	read("/api/v1/catalog-listings/"+prefixA.ID, &afterPrefixA)
	read("/api/v1/catalog-listings/"+prefixB.ID, &afterPrefixB)
	if afterPrefixA.Revision != prefixA.Revision+1 || afterPrefixB.Revision != prefixB.Revision+1 {
		t.Fatal("lost B response did not follow an actual commit")
	}
	report = decodeReport(run(true, proxy.URL, token, "resume", "--state-file", prefixState))
	if report.Summary.Counts["complete"] != 2 || report.Summary.Counts["no_op"] != 1 {
		t.Fatal(report)
	}
	mu.Lock()
	if len(posts) != prefixStart+3 || posts[prefixStart] == posts[prefixStart+1] || posts[prefixStart+1] != posts[prefixStart+2] || !bytes.Equal(bodies[prefixStart+1], bodies[prefixStart+2]) || ifMatches[prefixStart+1] != prefixOriginal.IfMatch || ifMatches[prefixStart+2] != prefixOriginal.IfMatch {
		t.Fatal("partial recovery changed or repeated original commands", posts)
	}
	mu.Unlock()
	read("/api/v1/catalog-listings/"+prefixA.ID, &afterPrefixA)
	read("/api/v1/catalog-listings/"+prefixB.ID, &afterPrefixB)
	if afterPrefixA.Revision != prefixA.Revision+1 || afterPrefixB.Revision != prefixB.Revision+1 {
		t.Fatal("partial recovery duplicated a Listing revision")
	}
	prefixRaw, err = os.ReadFile(prefixState) // #nosec G304 -- Check exact original evidence after explicit recovery.
	if err != nil {
		t.Fatal(err)
	}
	prefixReceipt, err = decodeMetadataReceiptEnvelope(prefixRaw)
	if err != nil || !prefixReceipt.Receipt.Commands[1].FirstAttempt.Equal(prefixOriginal.FirstAttempt) || prefixReceipt.Receipt.Commands[1].Key != prefixOriginal.Key || prefixReceipt.Receipt.Commands[1].IfMatch != prefixOriginal.IfMatch || prefixReceipt.Receipt.Commands[1].BodyDigest != prefixOriginal.BodyDigest {
		t.Fatal("partial recovery reset original bindings", err)
	}

	// Revocation after a committed response loss must not erase old uncertainty or send another command.
	deniedPlan := filepath.Join(dir, "plans", "denied.json")
	deniedState := filepath.Join(dir, "receipts", "denied.json")
	args = make([]string, 0, 5+2*len(listings))
	args = append(args, "preview", "--plan-file", deniedPlan, "--add-tag", "permission-proof")
	for _, listing := range listings {
		args = append(args, "--listing-id", listing.ID)
	}
	run(true, proxy.URL, token, args...)
	mu.Lock()
	drop = true
	mu.Unlock()
	report = decodeReport(run(false, proxy.URL, token, "apply", "--plan-file", deniedPlan, "--state-file", deniedState))
	if report.Disposition != "uncertain" {
		t.Fatal(report)
	}
	admin, err := runtime.Authenticator.Authenticate(ctx, "local-admin")
	if err != nil {
		t.Fatal(err)
	}
	adminCtx := identity.WithActor(ctx, admin)
	assignments, err := runtime.Identity.ListRoleAssignments(adminCtx, identity.RoleAssignmentListRequest{MembershipID: contributor.MembershipID, Limit: 100})
	if err != nil || len(assignments) == 0 {
		t.Fatal("missing owned contributor grants", err)
	}
	for _, assignment := range assignments {
		if _, err = runtime.Identity.RevokeRole(adminCtx, assignment.ID, "Test metadata recovery permission loss", "metadata-recovery-revoke", assignment.Revision); err != nil {
			t.Fatal(err)
		}
	}
	report = decodeReport(run(false, proxy.URL, token, "resume", "--state-file", deniedState))
	if report.Disposition != "uncertain" || report.Items[0].Disposition != "uncertain" || report.Items[1].Disposition != "not_processed" {
		t.Fatal(report)
	}
	mu.Lock()
	count = len(posts)
	mu.Unlock()
	if count != 12 {
		t.Fatal("revoked recovery sent another mutation", count)
	}

	// An authorized fresh plan can remove the last category and match a decomposed term without folding accents.
	removalBase, err := runtime.Catalog.GetListing(adminCtx, listings[2].ID)
	if err != nil {
		t.Fatal(err)
	}
	removal := inputs[2]
	removal.Tags = []string{"e\u0301", "é"}
	removal.Categories = []string{"operations"}
	removalBase, _, err = runtime.Catalog.CreateListingRevision(adminCtx, removalBase.ID, removal, removalBase.Revision)
	if err != nil {
		t.Fatal(err)
	}
	adminToken := clientSkillToken(t, "local-admin")
	removePlan := filepath.Join(dir, "plans", "remove.json")
	removeState := filepath.Join(dir, "receipts", "remove.json")
	run(true, proxy.URL, adminToken, "preview", "--plan-file", removePlan, "--listing-id", removalBase.ID, "--remove-tag", " E\u0301 ", "--remove-category", " Operations ")
	var removalReport metadataExecutionReport
	result := run(true, proxy.URL, adminToken, "apply", "--plan-file", removePlan, "--state-file", removeState)
	if json.Unmarshal(result, &removalReport) != nil || removalReport.Disposition != "complete" || len(removalReport.Items) != 1 || removalReport.Items[0].Disposition != "complete" {
		t.Fatal("unexpected removal outcome", string(result))
	}
	updated, err := runtime.Catalog.GetListing(adminCtx, removalBase.ID)
	if err != nil || updated.Revision != removalBase.Revision+1 || updated.CurrentReleaseID != removalBase.CurrentReleaseID || updated.CandidateRevisionID != removalReport.Items[0].ListingRevisionID {
		t.Fatal("removal did not install exactly one candidate while preserving the release", err)
	}
	response, err := requestRemote(ctx, remoteOptions{baseURL: backend.URL, tokenFile: adminToken, timeout: 20 * time.Second, path: "/api/v1/listing-revisions/" + updated.CandidateRevisionID, maxResponseBytes: metadataMaxResponseBytes})
	if err != nil {
		t.Fatal(err)
	}
	removed, err := decodeMetadataCandidate(response.Data)
	removal.Tags, removal.Categories = []string{"é"}, nil
	if err != nil || !metadataResultMatches(removed, &removal) {
		t.Fatal("removal lost the precomposed term or changed unselected metadata", err)
	}
}
