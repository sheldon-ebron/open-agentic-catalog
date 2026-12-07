//go:build integration

package functional_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type metadataResponse struct {
	backend, key, etag, location, ifMatch string
	body                                  []byte
	replayed                              bool
}

type metadataReplayProxy struct {
	url       string
	committed <-chan metadataResponse
	replay    <-chan metadataResponse
	drop      chan struct{}
	requests  atomic.Int64
}

func newMetadataReplayProxy(t *testing.T, address, peer, mutationPath string) *metadataReplayProxy {
	t.Helper()
	committed, replay := make(chan metadataResponse, 1), make(chan metadataResponse, 1)
	fixture := &metadataReplayProxy{committed: committed, replay: replay, drop: make(chan struct{})}
	var usePeer atomic.Bool
	lostResponse := errors.New("owned proxy dropped a committed metadata response")
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(request *httputil.ProxyRequest) {
			fixture.requests.Add(1)
			request.Out.URL.Scheme = "http"
			request.Out.URL.Host = address
			if usePeer.Load() {
				request.Out.URL.Host = peer
			}
			request.Out.Host = request.Out.URL.Host
		},
		ModifyResponse: func(response *http.Response) error {
			request := response.Request
			if request.Method != http.MethodPost || request.URL.Path != mutationPath || response.StatusCode != http.StatusCreated {
				return nil
			}
			raw, err := io.ReadAll(io.LimitReader(response.Body, (64<<10)+1))
			_ = response.Body.Close()
			if err != nil || len(raw) > 64<<10 {
				t.Error("owned metadata response exceeded the capture budget", err)
				return errors.New("invalid metadata response in fixture")
			}
			capture := metadataResponse{
				backend: request.URL.Host,
				key:     request.Header.Get("Idempotency-Key"), ifMatch: request.Header.Get("If-Match"),
				etag: response.Header.Get("ETag"), location: response.Header.Get("Location"), body: raw,
				replayed: response.Header.Get("Idempotency-Replayed") == "true",
			}
			if usePeer.CompareAndSwap(false, true) {
				committed <- capture
				select {
				case <-fixture.drop:
					return lostResponse
				case <-request.Context().Done():
					return request.Context().Err()
				}
			}
			select {
			case replay <- capture:
			default:
				t.Error("metadata recovery issued another successful mutation")
			}
			response.Body = io.NopCloser(bytes.NewReader(raw))
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, lostResponse) {
				connection, _, hijackErr := http.NewResponseController(w).Hijack()
				if hijackErr != nil {
					t.Error("could not drop the owned metadata connection", hijackErr)
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				_ = connection.Close()
				return
			}
			t.Error("owned metadata proxy exchange failed", err)
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	fixture.url = server.URL
	return fixture
}

func qualifyMetadataReceiptContention(ctx context.Context, t *testing.T, f processFixture, proxy *metadataReplayProxy, apply, competing *exec.Cmd, statePath string) metadataResponse {
	t.Helper()
	var stdout, stderr bytes.Buffer
	apply.Stdout, apply.Stderr = &stdout, &stderr
	if err := apply.Start(); err != nil {
		t.Fatal("start owned metadata apply", err)
	}
	wait := make(chan error, 1)
	done := make(chan struct{})
	go func() { defer close(done); wait <- apply.Wait() }()
	unblock := sync.OnceFunc(func() { close(proxy.drop) })
	defer unblock()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			_ = apply.Process.Kill()
			<-done
		}
	})
	var committed metadataResponse
	select {
	case committed = <-proxy.committed:
	case err := <-wait:
		t.Fatal("metadata apply exited before the response reached the barrier", err)
	case <-time.After(5 * time.Second):
		t.Fatal("metadata response never reached the barrier")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if committed.key == "" || committed.ifMatch == "" || committed.etag == "" || len(committed.body) == 0 || committed.replayed {
		t.Fatal("response barrier did not observe a new committed command")
	}
	readReceipt := func() []byte {
		t.Helper()
		raw, err := os.ReadFile(statePath) // #nosec G304 -- Exact fixture-owned recovery path.
		if err != nil {
			t.Fatal("read owned metadata receipt", err)
		}
		return raw
	}
	before, traffic := readReceipt(), proxy.requests.Load()
	f.run(ctx, competing, 1, "active receipt writer")
	if proxy.requests.Load() != traffic || !bytes.Equal(before, readReceipt()) {
		t.Fatal("competing process contacted the API or changed the held receipt")
	}
	// The first process still owns the receipt and has not seen the commit.
	// Drop the response now and wait for it to persist an uncertain outcome.
	unblock()
	select {
	case err := <-wait:
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || stderr.Len() == 0 {
			t.Fatalf("committed response loss did not stop the metadata CLI: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	f.counters(apply)
	var stopped struct {
		Disposition string
		Items       []struct{ Disposition, CommandState string }
	}
	decodeProcessJSON(t, stdout.Bytes(), &stopped)
	if stopped.Disposition != "uncertain" || len(stopped.Items) != 1 ||
		stopped.Items[0].Disposition != "uncertain" || stopped.Items[0].CommandState != "uncertain" {
		t.Fatalf("response loss did not preserve the original command's uncertainty: %+v", stopped)
	}
	return committed
}
