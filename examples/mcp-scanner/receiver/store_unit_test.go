package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Supply the settings row through the same narrow interface as the startup check.
type storedBinding struct {
	tenant, origin, digest string
	err                    error
}

func (b storedBinding) QueryRow(context.Context, string, ...any) pgx.Row { return b }

func (b storedBinding) Scan(dest ...any) error {
	if b.err != nil {
		return b.err
	}
	for i, value := range []string{b.tenant, b.origin, b.digest} {
		p, ok := dest[i].(*string)
		if !ok {
			return errors.New("expected a string column")
		}
		*p = value
	}
	return nil
}

func TestReceiverBindingRequiresEverySetting(t *testing.T) {
	stored := storedBinding{tenant: tenant, origin: "https://catalog.example.test", digest: strings.Repeat("a", 64)}
	if err := bindSettings(t.Context(), stored, tenant, stored.origin, stored.digest); err != nil {
		t.Fatal("matching receiver refused", err)
	}
	for _, tc := range []struct{ tenant, origin, digest string }{
		{resource, stored.origin, stored.digest},
		{tenant, "https://other.example.test", stored.digest},
		{tenant, stored.origin, strings.Repeat("b", 64)},
	} {
		err := bindSettings(t.Context(), stored, tc.tenant, tc.origin, tc.digest)
		if err == nil || err.Error() != "receiver_binding_mismatch" {
			t.Errorf("changed receiver binding %+v: %v", tc, err)
		}
	}
	stored.err = pgx.ErrNoRows
	if err := bindSettings(t.Context(), stored, tenant, stored.origin, stored.digest); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("missing binding must propagate the read failure", err)
	}
}

func TestNotificationCannotUseReconciliationIdentity(t *testing.T) {
	// The internal source is reserved. Refuse it before starting a transaction.
	store := &postgresStore{}
	event := Event{Source: reconciliationSource, ID: resource, Action: "listing.release.published", TargetID: release}
	if err := store.Accept(t.Context(), event, fixed); err == nil || err.Error() != "invalid_notification_source" {
		t.Fatal("reconciliation identity was not refused", err)
	}
}
