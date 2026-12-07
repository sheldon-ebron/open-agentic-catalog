package database

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/audit"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/federation"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jobs"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/standards/anstrust"
)

// trustCompletionRows prepares local retained evidence for an assessment that
// found no receipt. The repository receives the result and does no verification I/O.
func trustCompletionRows(t *testing.T, job jobs.Job, source federation.Source) (jobs.Job, json.RawMessage, audit.Record) {
	t.Helper()
	entry := []byte(`{"identifier":"urn:air:peer.example:agents:one","type":"application/a2a-agent-card+json","url":"https://peer.example/card","score":100,"source":"https://peer.example/search"}`)
	payload := jobs.TrustPayload{
		SourceID: source.ID, SourceRevision: source.Revision, SourcePolicyDigest: source.PolicyDigest, CredentialRevision: source.CredentialRevision,
		PolicyName: source.TrustVerificationPolicy, PolicyDigest: audit.DigestBytes([]byte("retained verifier policy")),
		Identifier: "urn:air:peer.example:agents:one", MediaType: "application/a2a-agent-card+json", Delivery: "url",
		ExactEntryDigest: audit.DigestBytes(entry), Entry: entry,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	job.Kind, job.PayloadVersion, job.Payload = jobs.TrustKind, 1, raw
	job.DeduplicationKey = jobs.TrustKind + ":" + source.ID + ":" + payload.ExactEntryDigest
	notAssessed := anstrust.Check{State: "not_assessed", Code: "prerequisite_failed"}
	assessment := jobs.TrustAssessment{
		SourceID: payload.SourceID, SourceRevision: payload.SourceRevision, PolicyName: payload.PolicyName, PolicyDigest: payload.PolicyDigest,
		Authority: "peer.example", ExactEntryDigest: payload.ExactEntryDigest, MediaType: payload.MediaType, Delivery: payload.Delivery,
		SoftwareTrust: "not_assessed", ArtifactIntegrity: "not_assessed", Rights: "not_assessed",
		Evidence: anstrust.Bundle{Profile: anstrust.Profile, Entry: entry, Receipt: []byte{}, Checkpoint: []byte{}, StatusToken: []byte{}},
		Assessment: anstrust.Result{
			Profile: anstrust.Profile, PolicyDigest: strings.TrimPrefix(payload.PolicyDigest, "sha256:"),
			EntryDigest: strings.TrimPrefix(payload.ExactEntryDigest, "sha256:"), CheckedAt: job.UpdatedAt,
			Receipt: anstrust.Check{State: "unavailable", Code: "receipt_missing"}, Producer: notAssessed, Log: notAssessed,
			Checkpoint: notAssessed, Inclusion: notAssessed, Target: notAssessed, Status: notAssessed,
		},
	}
	raw, err = json.Marshal(assessment)
	if err != nil {
		t.Fatal(err)
	}
	record, err := audit.NewRecord("00000000-0000-7000-8000-000000000057", job.TenantID,
		audit.Principal{ID: audit.PrincipalIDCatalogWorker, Type: audit.PrincipalServiceExecutor}, audit.ActionSourceTrustCompleted, "job", job.ID, "", audit.Execution{},
		map[string]any{"sourceId": source.ID, "sourceRevision": source.Revision, "entryDigest": payload.ExactEntryDigest, "policyDigest": payload.PolicyDigest,
			"resultDigest": audit.DigestBytes(raw), "currentRegistration": false, "jobId": job.ID, "jobKind": job.Kind, "jobAttempt": job.Attempt, "initiator": job.Actor},
		job.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	return job, raw, record
}

func TestTrustJobCompletionWritesOnlyWithBoundEvidenceAndReturnedLeaseUpdate(t *testing.T) {
	failure := errors.New("retained authority unavailable")
	for _, test := range []struct {
		name  string
		reads int
		code  catalog.ErrorCode
		cause error
	}{
		{name: "complete", reads: 3},
		{name: "job lookup failure", reads: 1, code: catalog.CodeDependencyUnavailable, cause: failure},
		{name: "ambiguous evidence", reads: 1, code: catalog.CodeInternal},
		{name: "source lookup failure", reads: 2, code: catalog.CodeDependencyUnavailable, cause: failure},
		{name: "malformed assessment", reads: 2, code: catalog.CodeInternal},
		{name: "unbound audit", reads: 2, code: catalog.CodeInternal},
		{name: "no lease update returned", reads: 3, code: catalog.CodeNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, tx, ctx, job := jobRepositoryFixture(t)
			_, _, _, source := federationAdapterFixture(t)
			source.TrustVerificationPolicy = "peer-authority"
			job.State, job.Attempt, job.LeaseOwner = jobs.StateRunning, 1, "worker-owner"
			job.LeaseExpiresAt = new(job.UpdatedAt.Add(time.Minute))
			job, result, record := trustCompletionRows(t, job, source)
			completed := job
			completed.State, completed.Progress, completed.Result = jobs.StateSucceeded, 100, result
			completed.LeaseOwner, completed.LeaseExpiresAt = "", nil
			tx.queryRows = []pgx.Row{scriptedValueRow(jobRepositoryValues(job)), federationSourceRow(t, source), scriptedValueRow(jobRepositoryValues(completed))}
			evidence := []audit.Record{record}
			switch test.name {
			case "job lookup failure":
				tx.queryRows[0] = scannerFunc(func(...any) error { return failure })
			case "ambiguous evidence":
				evidence = append(evidence, record)
			case "source lookup failure":
				tx.queryRows[1] = scannerFunc(func(...any) error { return failure })
			case "malformed assessment":
				result = json.RawMessage(`{"sourceRevision":"invalid"}`)
			case "unbound audit":
				facts, ok := evidence[0].Details["facts"].(map[string]any)
				if !ok {
					t.Fatal("trust audit fixture has no facts")
				}
				facts["resultDigest"] = audit.DigestBytes([]byte("different result"))
			case "no lease update returned":
				tx.queryRows[2] = scannerFunc(func(...any) error { return pgx.ErrNoRows })
			}

			got, err := store.Complete(ctx, job.TenantID, job.ID, job.LeaseOwner, job.UpdatedAt, result, evidence...)
			wantArgs := [][]any{{job.TenantID, job.ID}, {job.TenantID, source.ID}, {job.TenantID, job.ID, job.LeaseOwner, job.UpdatedAt, result}}
			if !reflect.DeepEqual(tx.queryRowArguments, wantArgs[:test.reads]) || tx.commits != 0 {
				t.Fatalf("trust completion lost exact selection or attempted an unexpected update: reads=%v, error=%v", tx.queryRowArguments, err)
			}
			if test.reads == 3 && !strings.HasPrefix(tx.queryRowStatements[2], "UPDATE jobs") {
				t.Fatalf("expected a conditional terminal update, got %v", tx.queryRowStatements[2])
			}
			if test.code == "" {
				if err != nil || !reflect.DeepEqual(got, completed) || tx.rollbacks != 0 || len(tx.statements) != 1 ||
					!strings.HasPrefix(strings.TrimSpace(tx.statements[0]), "INSERT INTO audit_events") ||
					tx.arguments[0][2] != job.TenantID || tx.arguments[0][4] != record.Action || tx.arguments[0][6] != job.ID {
					t.Fatalf("completion lost terminal result or its audit: Job=%+v, error=%v, writes=%v", got, err, tx.statements)
				}
				return
			}
			if catalog.ErrorCodeOf(err) != test.code || test.cause != nil && !errors.Is(err, test.cause) || !reflect.DeepEqual(got, jobs.Job{}) ||
				len(tx.statements) != 0 || tx.rollbacks != 1 {
				t.Fatalf("failed completion disclosed a terminal Job or attempted audit: Job=%+v, error=%v, writes=%v, rollbacks=%d", got, err, tx.statements, tx.rollbacks)
			}
		})
	}
}
