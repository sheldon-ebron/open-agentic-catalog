// Metadata receipt tests fix original-command identity, state shape and plan binding.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// metadataTestFrozen gives receipt tests a validated, checksummed independent plan fixture.
func metadataTestFrozen(t *testing.T) metadataPlanFile {
	t.Helper()
	raw, err := encodeMetadataPlan(metadataTestPlan(t))
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := decodeMetadataPlan(raw)
	if err != nil {
		t.Fatal(err)
	}
	return frozen
}

// TestMetadataReceiptBindings excludes no-ops and binds each original request to the frozen plan.
func TestMetadataReceiptBindings(t *testing.T) {
	plan := metadataTestFrozen(t)
	receipt, err := newMetadataReceipt(plan, "../plans/correction.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(receipt.Commands) != 2 || receipt.Commands[0].Key == receipt.Commands[1].Key {
		t.Fatal("allocate exactly two distinct keys", receipt)
	}
	raw, err := encodeMetadataReceipt(receipt, plan)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("firstAttempt")) || bytes.Contains(raw, []byte("bodyDigest")) || bytes.Contains(raw, []byte(`"ack"`)) || bytes.Contains(raw, []byte("Private name")) {
		t.Fatal("ready receipt leaks attempt fields or metadata", string(raw))
	}
	got, err := decodeMetadataReceipt(raw, plan)
	if err != nil || got.PlanDigest != plan.Digest {
		t.Fatal(got, err)
	}
	command := &receipt.Commands[0]
	command.State = "inflight"
	command.Path = "/api/v1/catalog-listings/" + plan.Plan.Items[0].ListingID + "/revisions"
	body, err := json.Marshal(plan.Plan.Items[0].ProposedRequest)
	if err != nil {
		t.Fatal(err)
	}
	command.BodyDigest = importDigest(body)
	command.IfMatch = `"rev-7"`
	command.FirstAttempt = time.Date(2026, 11, 22, 1, 0, 0, 0, time.UTC)
	if _, err = encodeMetadataReceipt(receipt, plan); err != nil {
		t.Fatal("valid inflight control", err)
	}
	for _, name := range []string{"body", "path", "etag", "order", "key", "plan", "barrier", "ack"} {
		t.Run(name, func(t *testing.T) {
			raw, _ := json.Marshal(receipt)
			var invalid metadataReceipt
			_ = json.Unmarshal(raw, &invalid)
			switch name {
			case "body":
				invalid.Commands[0].BodyDigest = importDigest([]byte("different"))
			case "path":
				invalid.Commands[0].Path += "/other"
			case "etag":
				invalid.Commands[0].IfMatch = `"rev-8"`
			case "order":
				invalid.Commands[0], invalid.Commands[1] = invalid.Commands[1], invalid.Commands[0]
			case "key":
				invalid.Commands[1].Key = invalid.Commands[0].Key
			case "plan":
				invalid.PlanDigest = importDigest([]byte("other"))
			case "barrier":
				invalid.Commands[1] = invalid.Commands[0]
				invalid.Commands[1].ListingID = plan.Plan.Items[1].ListingID
				invalid.Commands[1].Key += "a"
			case "ack":
				invalid.Commands[0].State = "acknowledged"
			}
			if _, err := encodeMetadataReceipt(invalid, plan); err == nil {
				t.Fatal("accepted invalid " + name)
			}
		})
	}
}

// TestMetadataReceiptStrictControls tests syntax/presence separately from checksums.
func TestMetadataReceiptStrictControls(t *testing.T) {
	plan := metadataTestFrozen(t)
	receipt, _ := newMetadataReceipt(plan, "plan.json")
	raw, err := encodeMetadataReceipt(receipt, plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		strings.Replace(string(raw), `"format":1`, `"format":1,"unknown":1`, 1),
		strings.Replace(string(raw), `"format":1`, `"format":1,"format":1`, 1),
		strings.Replace(string(raw), `"state":"ready"`, `"state":null`, 1),
		strings.Replace(string(raw), `"state":"ready",`, ``, 1),
		strings.Replace(string(raw), `"method":"POST"`, `"method":"POST","path":""`, 1),
		strings.Replace(string(raw), `"planPath":"plan.json"`, `"planPath":"/plan.json"`, 1),
		string(raw) + `{}`, strings.Repeat(" ", metadataMaxReceiptBytes+1),
	} {
		if _, err := decodeMetadataReceipt([]byte(bad), plan); err == nil {
			t.Fatal("accepted malformed receipt")
		}
	}
}

// TestMetadataPlanReference resolves from the receipt, never the current working directory.
func TestMetadataPlanReference(t *testing.T) {
	state := filepath.Join(string(filepath.Separator), "private", "receipts", "progress.json")
	got, err := metadataReferencedPlan(state, "../plans/correction.json")
	if err != nil || got != filepath.Join(string(filepath.Separator), "private", "plans", "correction.json") {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"", "/absolute.json", "a/../plan.json", "./plan.json", "bad\x00name"} {
		if _, err := metadataReferencedPlan(state, bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

// TestMetadataReceiptFixedEncoding checks deterministic bytes independently of the encoder's checksum function.
func TestMetadataReceiptFixedEncoding(t *testing.T) {
	plan := metadataTestFrozen(t)
	receipt, err := newMetadataReceipt(plan, "../plans/plan.json")
	if err != nil {
		t.Fatal(err)
	}
	receipt.Commands[0].Key = "metadata-000000000000000000000000000000000000000000000001"
	receipt.Commands[1].Key = "metadata-000000000000000000000000000000000000000000000002"
	raw, err := encodeMetadataReceipt(receipt, plan)
	if err != nil {
		t.Fatal(err)
	}
	expected := `{"format":1,"planPath":"../plans/plan.json","planDigest":"` + plan.Digest + `","origin":"https://catalog.example","principal":{"tenantId":"00000000-0000-7000-8000-000000000001","realmId":"00000000-0000-7000-8000-000000000002","membershipId":"00000000-0000-7000-8000-000000000003","subject":"contributor"},"commands":[{"listingId":"00000000-0000-7000-8000-000000000010","state":"ready","key":"metadata-000000000000000000000000000000000000000000000001","method":"POST"},{"listingId":"00000000-0000-7000-8000-000000000011","state":"ready","key":"metadata-000000000000000000000000000000000000000000000002","method":"POST"}]}`
	hash := sha256.Sum256([]byte(expected))
	want := `{"receipt":` + expected + `,"digest":"sha256:` + hex.EncodeToString(hash[:]) + `"}`
	if string(raw) != want {
		t.Fatalf("encoding drift\n%s\nwant\n%s", raw, want)
	}
}

// FuzzMetadataReceiptCodec admits only bounded self-consistent state bound to the unchanged plan.
func FuzzMetadataReceiptCodec(f *testing.F) {
	var payload metadataPlan
	if err := json.Unmarshal([]byte(metadataTestFixedPayload), &payload); err != nil {
		f.Fatal(err)
	}
	raw, err := encodeMetadataPlan(payload)
	if err != nil {
		f.Fatal(err)
	}
	plan, err := decodeMetadataPlan(raw)
	if err != nil {
		f.Fatal(err)
	}
	receipt, err := newMetadataReceipt(plan, "../plans/plan.json")
	if err != nil {
		f.Fatal(err)
	}
	seed, err := encodeMetadataReceipt(receipt, plan)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed)
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"receipt":null,"digest":"sha256:bad"}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		receipt, err := decodeMetadataReceipt(raw, plan)
		if err != nil {
			return
		}
		encoded, err := encodeMetadataReceipt(receipt, plan)
		if err != nil {
			t.Fatal("admitted receipt cannot encode", err)
		}
		decoded, err := decodeMetadataReceipt(encoded, plan)
		if err != nil || decoded.PlanDigest != plan.Digest {
			t.Fatal("admitted receipt lost its plan", err)
		}
	})
}

// TestMetadataReceiptRejectsContradictoryShapes checks each state field against an otherwise valid attempted command.
func TestMetadataReceiptRejectsContradictoryShapes(t *testing.T) {
	plan := metadataTestFrozen(t)
	base, err := newMetadataReceipt(plan, "../plans/plan.json")
	if err != nil {
		t.Fatal(err)
	}
	command := &base.Commands[0]
	body, err := json.Marshal(plan.Plan.Items[0].ProposedRequest)
	if err != nil {
		t.Fatal(err)
	}
	command.State = "inflight"
	command.Path = metadataRevisionPath(command.ListingID)
	command.BodyDigest = importDigest(body)
	command.IfMatch = plan.Plan.Items[0].Base.ListingETag
	command.FirstAttempt = time.Now().UTC()
	if _, err = encodeMetadataReceipt(base, plan); err != nil {
		t.Fatal("valid control", err)
	}
	for _, fault := range []string{"missing command", "unknown state", "ready with intent", "ready correlation", "invalid key", "long correlation", "unsafe correlation", "unexpected ack", "bad ack ID", "bad ack digest", "bad ack ETag", "ack not successor", "ack reuses base"} {
		t.Run(fault, func(t *testing.T) {
			encoded, err := json.Marshal(base)
			if err != nil {
				t.Fatal(err)
			}
			var receipt metadataReceipt
			if err = json.Unmarshal(encoded, &receipt); err != nil {
				t.Fatal(err)
			}
			command := &receipt.Commands[0]
			switch fault {
			case "missing command":
				receipt.Commands = receipt.Commands[:1]
			case "unknown state":
				command.State = "other"
			case "ready with intent":
				command.State = "ready"
			case "ready correlation":
				receipt.Commands[1].RequestID = "unexpected"
			case "invalid key":
				command.Key = "metadata-unsafe-key#"
			case "long correlation":
				command.RequestID = strings.Repeat("x", 129)
			case "unsafe correlation":
				command.RequestID = "unsafe\ncorrelation"
			default:
				command.Ack = &metadataAcknowledgement{ListingRevisionID: metadataTestID(800), ListingRevisionDigest: importDigest([]byte("ack")), ListingETag: `"rev-8"`}
				if fault != "unexpected ack" {
					command.State = "acknowledged"
				}
				if fault == "bad ack ID" {
					command.Ack.ListingRevisionID = "not-a-uuid"
				}
				if fault == "bad ack digest" {
					command.Ack.ListingRevisionDigest = "wrong"
				}
				if fault == "bad ack ETag" {
					command.Ack.ListingETag = `W/"rev-8"`
				}
				if fault == "ack not successor" {
					command.Ack.ListingETag = `"rev-7"`
				}
				if fault == "ack reuses base" {
					command.Ack.ListingRevisionID = plan.Plan.Items[0].Base.CandidateRevisionID
				}
			}
			if _, err := encodeMetadataReceipt(receipt, plan); err == nil {
				t.Fatal("contradictory receipt accepted", fault)
			}
		})
	}
}

// TestMetadataReceiptLoadRejectsInvalidAcknowledgement proves the saved-receipt loading path used by resume.
// Each file carries a correct checksum, so only the acknowledgement check can reject it.
func TestMetadataReceiptLoadRejectsInvalidAcknowledgement(t *testing.T) {
	plan := metadataTestFrozen(t)
	item := plan.Plan.Items[0]
	for _, fault := range []string{"valid control", "not successor", "reuses base candidate"} {
		t.Run(fault, func(t *testing.T) {
			receipt, err := newMetadataReceipt(plan, "../plans/plan.json")
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(item.ProposedRequest)
			if err != nil {
				t.Fatal(err)
			}
			command := &receipt.Commands[0]
			command.State = "acknowledged"
			command.Path = metadataRevisionPath(command.ListingID)
			command.BodyDigest = importDigest(body)
			command.IfMatch = item.Base.ListingETag
			command.FirstAttempt = time.Now().UTC()
			command.Ack = &metadataAcknowledgement{ListingRevisionID: metadataTestID(800), ListingRevisionDigest: importDigest([]byte("ack")), ListingETag: `"rev-8"`}
			switch fault {
			case "not successor":
				command.Ack.ListingETag = `"rev-7"`
			case "reuses base candidate":
				command.Ack.ListingRevisionID = item.Base.CandidateRevisionID
			}
			payload, err := json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(metadataReceiptFile{Receipt: receipt, Digest: importDigest(payload)})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = decodeMetadataReceiptEnvelope(raw); err != nil {
				t.Fatal("checksum must be valid so only the acknowledgement check can reject", err)
			}
			_, err = decodeMetadataReceipt(raw, plan)
			if fault == "valid control" {
				if err != nil {
					t.Fatal("valid successor acknowledgement rejected", err)
				}
			} else if err == nil {
				t.Fatal("invalid acknowledgement accepted on load", fault)
			}
		})
	}
}
