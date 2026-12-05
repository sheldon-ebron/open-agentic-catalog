// Metadata receipts bind bounded durable progress to one unchanged frozen plan.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jsondoc"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/safeerr"
)

const metadataMaxReceiptBytes = 1 << 20

type metadataAcknowledgement struct {
	ListingRevisionID     string `json:"listingRevisionId"`
	ListingRevisionDigest string `json:"listingRevisionDigest"`
	ListingETag           string `json:"listingETag"`
}

type metadataCommandRecord struct {
	ListingID    string                   `json:"listingId"`
	State        string                   `json:"state"`
	Key          string                   `json:"key"`
	Method       string                   `json:"method"`
	Path         string                   `json:"path,omitempty"`
	BodyDigest   string                   `json:"bodyDigest,omitempty"`
	IfMatch      string                   `json:"ifMatch,omitempty"`
	FirstAttempt time.Time                `json:"firstAttempt,omitzero"`
	RequestID    string                   `json:"requestId,omitempty"`
	Ack          *metadataAcknowledgement `json:"ack,omitempty"`
}

type metadataReceipt struct {
	Format     int                     `json:"format"`
	PlanPath   string                  `json:"planPath"`
	PlanDigest string                  `json:"planDigest"`
	Origin     string                  `json:"origin"`
	Principal  remotePrincipal         `json:"principal"`
	Commands   []metadataCommandRecord `json:"commands"`
}

type metadataReceiptFile struct {
	Receipt metadataReceipt `json:"receipt"`
	Digest  string          `json:"digest"`
}

// metadataReferencedPlan admits clean relative references, including parent folders, anchored at the receipt directory.
func metadataReferencedPlan(state, reference string) (string, error) {
	if reference == "" || len(reference) > 4096 || !utf8.ValidString(reference) || strings.ContainsRune(reference, 0) || filepath.IsAbs(reference) || filepath.Clean(reference) != reference || reference == "." {
		return "", safeerr.New("metadata: invalid receipt-relative plan reference")
	}
	absolute, err := filepath.Abs(state)
	if err != nil {
		return "", safeerr.New("metadata: invalid receipt location")
	}
	return filepath.Join(filepath.Dir(absolute), reference), nil
}

// newMetadataReceipt allocates one original key per changed item; callers must persist before dispatch.
func newMetadataReceipt(plan metadataPlanFile, reference string) (metadataReceipt, error) {
	receipt := metadataReceipt{Format: 1, PlanPath: reference, PlanDigest: plan.Digest, Origin: plan.Plan.Origin, Principal: plan.Plan.Principal, Commands: []metadataCommandRecord{}}
	for _, item := range plan.Plan.Items {
		if !item.IsNoOp {
			var key [24]byte
			if _, err := rand.Read(key[:]); err != nil {
				return receipt, safeerr.New("metadata: cannot allocate command keys")
			}
			receipt.Commands = append(receipt.Commands, metadataCommandRecord{ListingID: item.ListingID, State: "ready", Key: "metadata-" + hex.EncodeToString(key[:]), Method: http.MethodPost})
		}
	}
	return receipt, validateMetadataReceipt(receipt, plan)
}

// metadataRevisionPath fixes the existing Listing revision route without accepting caller paths.
func metadataRevisionPath(id string) string { return "/api/v1/catalog-listings/" + id + "/revisions" }

// metadataValidETag accepts the strong positive revision ETags owned by the Listing API.
func metadataValidETag(etag string) bool {
	n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(etag, `"rev-`), `"`), 10, 64)
	return err == nil && n > 0 && importETag(etag, n)
}

// validateMetadataReceipt enforces original bindings and the acknowledged-prefix/one-stop/ready-suffix barrier.
func validateMetadataReceipt(receipt metadataReceipt, plan metadataPlanFile) error {
	fail := safeerr.New("metadata: invalid receipt or frozen-plan binding")
	payload, err := json.Marshal(plan.Plan)
	if err != nil || validateMetadataPlan(plan.Plan) != nil || importDigest(payload) != plan.Digest || receipt.Format != 1 || receipt.PlanDigest != plan.Digest || receipt.Origin != plan.Plan.Origin || receipt.Principal != plan.Plan.Principal {
		return fail
	}
	if _, err := metadataReferencedPlan("progress.json", receipt.PlanPath); err != nil {
		return fail
	}
	changed := []metadataItem{}
	for _, item := range plan.Plan.Items {
		if !item.IsNoOp {
			changed = append(changed, item)
		}
	}
	if len(receipt.Commands) != len(changed) || receipt.Commands == nil {
		return fail
	}
	keys := map[string]bool{}
	barrier := false
	for i, command := range receipt.Commands {
		item := changed[i]
		if command.ListingID != item.ListingID || command.Method != http.MethodPost || len(command.Key) < 16 || len(command.Key) > 128 || keys[command.Key] {
			return fail
		}
		for _, c := range command.Key {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return fail
			}
		}
		keys[command.Key] = true
		if barrier && command.State != "ready" {
			return fail
		}
		if command.State != "acknowledged" {
			barrier = true
		}
		if command.State == "ready" {
			if command.Path != "" || command.BodyDigest != "" || command.IfMatch != "" || !command.FirstAttempt.IsZero() || command.RequestID != "" || command.Ack != nil {
				return fail
			}
			continue
		}
		if command.State != "inflight" && command.State != "uncertain" && command.State != "failed" && command.State != "acknowledged" {
			return fail
		}
		body, err := json.Marshal(item.ProposedRequest)
		if err != nil || command.Path != metadataRevisionPath(item.ListingID) || command.BodyDigest != importDigest(body) || command.IfMatch != item.Base.ListingETag || command.FirstAttempt.IsZero() || command.FirstAttempt.Year() < 1 || command.FirstAttempt.Year() > 9999 || !metadataCorrelationValid(command.RequestID) {
			return fail
		}
		if command.State == "acknowledged" {
			ack := command.Ack
			if ack == nil || !canonicalMetadataID(ack.ListingRevisionID) || !importDigestValid(ack.ListingRevisionDigest) || !metadataValidETag(ack.ListingETag) || !metadataAckFollowsBase(item, ack.ListingRevisionID, ack.ListingETag) {
				return fail
			}
		} else if command.Ack != nil {
			return fail
		}
	}
	return nil
}

// metadataAckFollowsBase requires the one-step Listing successor of the frozen base and a new immutable candidate.
func metadataAckFollowsBase(item metadataItem, revisionID, etag string) bool {
	base, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(item.Base.ListingETag, `"rev-`), `"`), 10, 64)
	return err == nil && importETag(etag, base+1) && revisionID != item.Base.CandidateRevisionID
}

// metadataCorrelationValid excludes unrestricted response text from durable progress.
func metadataCorrelationValid(value string) bool {
	if len(value) > 128 {
		return false
	}
	for _, c := range value {
		if c < 33 || c > 126 {
			return false
		}
	}
	return true
}

// encodeMetadataReceipt bounds and checksums the complete validated progress payload.
func encodeMetadataReceipt(receipt metadataReceipt, plan metadataPlanFile) ([]byte, error) {
	if err := validateMetadataReceipt(receipt, plan); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(receipt)
	if err != nil {
		return nil, safeerr.New("metadata: cannot encode receipt")
	}
	raw, err := json.Marshal(metadataReceiptFile{Receipt: receipt, Digest: importDigest(payload)})
	if err != nil || len(raw) > metadataMaxReceiptBytes {
		return nil, safeerr.New("metadata: receipt exceeds its byte budget")
	}
	return raw, nil
}

// decodeMetadataReceipt verifies closed controls, exact field presence, checksum and plan binding.
func decodeMetadataReceipt(raw []byte, plan metadataPlanFile) (metadataReceipt, error) {
	file, err := decodeMetadataReceiptEnvelope(raw)
	if err != nil {
		return file.Receipt, err
	}
	return file.Receipt, validateMetadataReceipt(file.Receipt, plan)
}

// decodeMetadataReceiptEnvelope validates the bounded self-checksum before using its plan reference.
func decodeMetadataReceiptEnvelope(raw []byte) (metadataReceiptFile, error) {
	var file metadataReceiptFile
	fail := safeerr.New("metadata: invalid or oversized receipt")
	if len(raw) > metadataMaxReceiptBytes || jsondoc.DecodeNumbers(raw, &file) != nil {
		return file, fail
	}
	outer, ok := metadataObject(raw, "receipt", "digest")
	if !ok {
		return file, fail
	}
	receipt, ok := metadataObject(outer["receipt"], "format", "planPath", "planDigest", "origin", "principal", "commands")
	if !ok {
		return file, fail
	}
	if _, ok := metadataObject(receipt["principal"], "tenantId", "realmId", "membershipId", "subject"); !ok {
		return file, fail
	}
	var commands []json.RawMessage
	if json.Unmarshal(receipt["commands"], &commands) != nil {
		return file, fail
	}
	for _, raw := range commands {
		fields, ok := metadataObject(raw, "listingId", "state", "key", "method")
		if !ok {
			return file, fail
		}
		var state string
		_ = json.Unmarshal(fields["state"], &state)
		for _, name := range []string{"path", "bodyDigest", "ifMatch", "firstAttempt"} {
			_, present := fields[name]
			if present != (state != "ready") {
				return file, fail
			}
		}
		if state == "ready" {
			if _, ok := fields["requestId"]; ok {
				return file, fail
			}
		}
		ack, present := fields["ack"]
		if present != (state == "acknowledged") {
			return file, fail
		}
		if present {
			if _, ok := metadataObject(ack, "listingRevisionId", "listingRevisionDigest", "listingETag"); !ok {
				return file, fail
			}
		}
	}
	payload, err := json.Marshal(file.Receipt)
	if err != nil || !importDigestValid(file.Digest) || importDigest(payload) != file.Digest {
		return file, fail
	}
	if _, err := metadataReferencedPlan("progress.json", file.Receipt.PlanPath); err != nil {
		return file, fail
	}
	return file, nil
}
