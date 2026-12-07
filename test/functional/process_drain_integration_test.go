//go:build integration

package functional_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/platform/config"
)

func qualifyProcessCommandDrain(ctx context.Context, t *testing.T, f processFixture, owner *pgx.Conn, cfg config.Config, apiDSN, survivor string) {
	t.Helper()
	f.t = t
	cfg.HTTP.Address = processAddress(ctx, t)
	cfg.HTTP.PublicBaseURL = "http://" + cfg.HTTP.Address
	process, waitProcess := f.startProcessWithWait(ctx, "api", apiDSN, f.configuration("draining-command", cfg), cfg.HTTP.Address)

	hold, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal("begin owned database barrier", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = hold.Rollback(cleanup)
	}()
	if _, err := hold.Exec(ctx, "LOCK TABLE namespaces IN SHARE MODE"); err != nil {
		t.Fatal("acquire owned namespace barrier", err)
	}
	const (
		path = "/api/v1/namespaces"
		body = `{"slug":"process-drain","displayName":"Complete while draining"}`
		key  = "native-drain-namespace-command"
	)
	window, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(window, http.MethodPost, cfg.HTTP.PublicBaseURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer local-admin")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", key)
	client := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	result := make(chan settingsExchange, 1)
	go func() {
		response, err := client.Do(request) // #nosec G704 -- Invocation-owned literal loopback API.
		if err != nil {
			result <- settingsExchange{err: err}
			return
		}
		defer func() { _ = response.Body.Close() }()
		raw, err := io.ReadAll(io.LimitReader(response.Body, (64<<10)+1))
		result <- settingsExchange{status: response.StatusCode, body: raw, headers: response.Header, err: err}
	}()
	awaitProcessCondition(window, t, "the admitted namespace create to reach its database lock", func() bool {
		select {
		case finished := <-result:
			t.Fatalf("owned write finished before its lock was observed: HTTP %d, err=%v", finished.status, finished.err)
		default:
		}
		var blocked bool
		err := hold.QueryRow(window, `SELECT EXISTS (
 SELECT 1 FROM pg_locks
 WHERE relation='namespaces'::regclass AND mode='RowExclusiveLock' AND NOT granted
   AND pg_backend_pid()=ANY(pg_blocking_pids(pid))
)`).Scan(&blocked)
		if err != nil {
			t.Fatal("observe owned command wait", err)
		}
		return blocked
	})
	if err := process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal("signal the selected API to drain", err)
	}
	awaitProcessCondition(window, t, "the draining API to stop accepting new connections", func() bool {
		var dialer net.Dialer
		connection, err := dialer.DialContext(window, "tcp", cfg.HTTP.Address)
		if err == nil {
			_ = connection.Close()
			return false
		}
		return errors.Is(err, syscall.ECONNREFUSED)
	})
	if err := hold.Rollback(window); err != nil {
		t.Fatal("release owned namespace barrier", err)
	}
	var original settingsExchange
	select {
	case original = <-result:
	case <-window.Done():
		t.Fatal("accepted write did not finish in its drain window", window.Err())
	}
	if window.Err() != nil || original.err != nil || original.status != http.StatusCreated || len(original.body) > 64<<10 ||
		original.headers.Get("ETag") != `"rev-1"` || original.headers.Get("Idempotency-Replayed") != "" {
		t.Fatalf("draining API did not return the initial creation: HTTP %d err=%v", original.status, original.err)
	}
	waitProcess()
	var namespace catalog.Namespace
	decodeProcessJSON(t, original.body, &namespace)
	if namespace.ID == "" || namespace.TenantID != f.tenantID || namespace.Slug != "process-drain" || original.headers.Get("Location") != path+"/"+namespace.ID {
		t.Fatal("draining API completed a different namespace command")
	}
	replay := processExchange(ctx, t, survivor, http.MethodPost, path, "local-admin", body, key, "", http.StatusCreated)
	if replay.headers.Get("Idempotency-Replayed") != "true" || !bytes.Equal(replay.body, original.body) ||
		replay.headers.Get("ETag") != original.headers.Get("ETag") || replay.headers.Get("Location") != original.headers.Get("Location") {
		t.Fatal("surviving API did not replay the exact retained namespace creation")
	}
	var namespaces, audits, events int
	err = owner.QueryRow(ctx, `SELECT
(SELECT count(*) FROM namespaces WHERE tenant_id=$1 AND slug='process-drain' AND id=$2),
(SELECT count(*) FROM audit_events WHERE tenant_id=$1 AND target_id=$2::text AND action='namespace.created'),
(SELECT count(*) FROM outbox_events WHERE tenant_id=$1 AND subject=$2::text AND event_type='com.open.agentic.catalog.namespace.created.v1')`,
		f.tenantID, namespace.ID).Scan(&namespaces, &audits, &events)
	if err != nil || namespaces != 1 || audits != 1 || events != 1 {
		t.Fatalf("drain/replay business effects: namespaces=%d audits=%d events=%d err=%v", namespaces, audits, events, err)
	}
}
