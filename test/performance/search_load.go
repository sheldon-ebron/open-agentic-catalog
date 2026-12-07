package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/jsondoc"
	"github.com/open-agentic-catalog/open-agentic-catalog/test/performance/arrival"
)

type loadInput struct {
	Address     string `json:"address"`
	Reader      string `json:"reader"`
	Digest      string `json:"digest"`
	APIDeadline string `json:"apiDeadline"`
}

func readClientCPU() *arrival.CPU {
	raw, err := os.ReadFile("/sys/fs/cgroup/cpu.stat")
	if err != nil {
		return nil
	}
	stats := map[string]uint64{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		n, e := strconv.ParseUint(value, 10, 64)
		if e == nil {
			stats[key] = n
		}
	}
	usage, u := stats["usage_usec"]
	throttle, t := stats["throttled_usec"]
	periods, p := stats["nr_throttled"]
	if !u || !t || !p {
		return nil
	}
	return &arrival.CPU{UsageUsec: usage, ThrottledUsec: throttle, ThrottledPeriods: periods}
}

// Prepare the byte matcher from a fully decoded and independently validated
// reference. Only the single top-level opaque cursor may vary on the fast path.
func loadPageMatcher(body []byte, digest string) (func([]byte) bool, error) {
	selection := scaleProfile{Case: "common", Items: 1000}
	if _, err := validateScale(body, &selection); err != nil {
		return nil, err
	}
	hash, err := scaleDigest(body, &selection)
	if err != nil || hex.EncodeToString(hash[:]) != digest {
		return nil, errors.New("unexpected Search reference digest")
	}
	prefix, suffix, err := splitLoadCursor(body)
	if err != nil {
		return nil, err
	}
	// The fallback keeps wire-field presence and does not round JSON numbers.
	normalized := func(raw []byte) (map[string]any, bool) {
		if jsondoc.Validate(raw) != nil {
			return nil, false
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var value map[string]any
		if d.Decode(&value) != nil {
			return nil, false
		}
		cursor, ok := value["nextCursor"].(string)
		if !ok || len(cursor) == 0 || len(cursor) > catalog.MaxCatalogCursorBytes {
			return nil, false
		}
		delete(value, "nextCursor")
		return value, true
	}
	expected, ok := normalized(body)
	if !ok {
		return nil, errors.New("invalid reference page")
	}
	return func(candidate []byte) bool {
		if len(candidate) > len(prefix)+len(suffix)+2 && bytes.HasPrefix(candidate, prefix) && bytes.HasSuffix(candidate, suffix) {
			token := candidate[len(prefix) : len(candidate)-len(suffix)]
			if len(token) <= catalog.MaxCatalogCursorBytes+2 && token[0] == '"' && token[len(token)-1] == '"' {
				// All unescaped printable ASCII bytes are valid JSON string contents except quote and backslash.
				plain := true
				for _, b := range token[1 : len(token)-1] {
					if b < ' ' || b > '~' || b == '"' || b == '\\' {
						plain = false
						break
					}
				}
				if plain {
					return true
				}
			}
		}
		// Alternate JSON encodings must still match exactly, with required wire fields.
		got, ok := normalized(candidate)
		return ok && reflect.DeepEqual(expected, got)
	}, nil
}

// Locate the top-level cursor value once, preserving the reference's exact wire encoding.
func splitLoadCursor(body []byte) (prefix, suffix []byte, err error) {
	d := json.NewDecoder(bytes.NewReader(body))
	if _, err := d.Token(); err != nil {
		return nil, nil, err
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, nil, err
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, nil, err
		}
		if key == "nextCursor" {
			end := int(d.InputOffset())
			return body[:end-len(value)], body[end:], nil
		}
	}
	return nil, nil, errors.New("missing Search reference cursor")
}

// Preserve public problem codes, never free-form detail, IDs or arbitrary text.
func loadHTTPCode(status int, body []byte) string {
	key := strconv.Itoa(status)
	var p struct {
		Code catalog.ErrorCode `json:"code"`
	}
	if jsondoc.Validate(body) != nil || json.Unmarshal(body, &p) != nil {
		return key
	}
	switch p.Code {
	case catalog.CodeInvalidArgument, catalog.CodeNotFound, catalog.CodeMethodNotAllowed, catalog.CodeConflict, catalog.CodePreconditionFailed, catalog.CodeUnauthenticated, catalog.CodeForbidden, catalog.CodeValidationFailed, catalog.CodeVersionSealed, catalog.CodeSeparationOfDuties, catalog.CodeInvalidTransition, catalog.CodeIdempotencyKeyReused, catalog.CodeDependencyUnavailable, catalog.CodeWebhookTestBusy, catalog.CodeUnsupportedProfile, catalog.CodePublicationNotReady, catalog.CodeSourcePolicyDenied, catalog.CodeAuditExportRangeTooLarge, catalog.CodeWorkLimitExceeded, catalog.CodeRequestDeadlineExceeded, catalog.CodeInternal:
		return key + "/" + string(p.Code)
	default:
		return key
	}
}

func loadExchange(client *http.Client, url, token string, match func([]byte) bool) func(context.Context) arrival.Response {
	return searchExchange(client, url, token, `{"text":"commonterm","limit":20}`, match)
}

func searchExchange(client *http.Client, url, token, body string, match func([]byte) bool) func(context.Context) arrival.Response {
	return func(ctx context.Context) arrival.Response {
		var acquiring time.Time
		var acquired *time.Duration
		trace := &httptrace.ClientTrace{
			GetConn: func(string) { acquiring = time.Now() },
			GotConn: func(httptrace.GotConnInfo) {
				if !acquiring.IsZero() {
					d := time.Since(acquiring)
					acquired = &d
				}
			},
		}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			return arrival.Response{Outcome: arrival.Transport, Received: time.Now()}
		}
		// A non-empty non-rewindable POST with no idempotency key cannot be retried by this HTTP/1 transport.
		req.GetBody = nil
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return arrival.Response{Outcome: string(classifyRequest(err)), Received: time.Now(), ConnectionWait: acquired}
		}
		defer func() { _ = resp.Body.Close() }()
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
		result := arrival.Response{Received: time.Now(), ConnectionWait: acquired}
		switch {
		case readErr != nil:
			result.Outcome = string(classifyRequest(readErr))
			if resp.StatusCode != http.StatusOK {
				result.StatusCode = strconv.Itoa(resp.StatusCode)
			}
		case resp.StatusCode != http.StatusOK:
			result.Outcome = arrival.HTTPError
			result.StatusCode = loadHTTPCode(resp.StatusCode, raw)
		case len(raw) > 1<<20 || !match(raw):
			result.Outcome = arrival.Incorrect
		default:
			result.Outcome = arrival.Correct
		}
		return result
	}
}

func runLoadTrial(ctx context.Context, group *arrival.Group, schedule arrival.Config, deadline time.Duration, origin time.Time, url, token string, match func([]byte) bool) (arrival.Trial, error) {
	client := boundedHTTPPool(deadline, deadline, schedule.InFlight)
	// Keep redirects as observed HTTP statuses without contacting their locations.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	defer client.CloseIdleConnections()
	before := readClientCPU()
	report, err := group.Run(ctx, schedule, deadline, origin, loadExchange(client, url, token, match))
	trial := arrival.Trial{Report: report}
	trial.CPU = clientCPUDelta(before, readClientCPU())
	return trial, err
}

func clientCPUDelta(before, after *arrival.CPU) *arrival.CPU {
	if before != nil && after != nil && after.UsageUsec >= before.UsageUsec && after.ThrottledUsec >= before.ThrottledUsec && after.ThrottledPeriods >= before.ThrottledPeriods {
		return &arrival.CPU{UsageUsec: after.UsageUsec - before.UsageUsec, ThrottledUsec: after.ThrottledUsec - before.ThrottledUsec, ThrottledPeriods: after.ThrottledPeriods - before.ThrottledPeriods}
	}
	return nil
}

func parseLoadInput(input io.Reader) (loadInput, time.Duration, error) {
	var in loadInput
	raw, err := io.ReadAll(io.LimitReader(input, (16<<10)+1))
	if err != nil || len(raw) > 16<<10 || decodeScale(raw, &in) != nil || in.Reader == "" {
		return in, 0, errors.New("invalid owned load inputs")
	}
	address, err := netip.ParseAddrPort(in.Address)
	if err != nil || !netip.MustParsePrefix("10.96.0.0/16").Contains(address.Addr()) || address.Port() != 8080 {
		return in, 0, errors.New("invalid owned Search Service")
	}
	if digest, e := hex.DecodeString(in.Digest); e != nil || len(digest) != 32 {
		return in, 0, errors.New("invalid reference digest")
	}
	api, err := time.ParseDuration(in.APIDeadline)
	if err != nil || api <= 0 || api > 58*time.Second {
		return in, 0, errors.New("invalid API deadline")
	}
	return in, api, nil
}
func runSearchLoad(ctx context.Context, input io.Reader, output io.Writer) error {
	in, api, err := parseLoadInput(input)
	if err != nil {
		return err
	}
	deadline := api + 2*time.Second
	client := boundedHTTPClient(deadline, deadline)
	defer client.CloseIdleConnections()
	q, _, _ := (&scaleProfile{Case: "common", Items: 1000}).query()
	body, err := referenceSearch(ctx, client, in.Address, in.Reader, q)
	if err != nil {
		return err
	}
	return qualifySearchLoad(ctx, in, api, body, output)
}

func qualifySearchLoad(ctx context.Context, in loadInput, api time.Duration, body []byte, output io.Writer) error {
	match, err := loadPageMatcher(body, in.Digest)
	if err != nil {
		return err
	}
	result, err := calibrateReaders(ctx, api, body, match, 1)
	if err != nil {
		return err
	}
	if result.Calibrated() {
		result.Service, result.Probe, err = runServiceSmoke(ctx, api+2*time.Second, "http://"+in.Address+"/api/v1/catalog/search", in.Reader, match)
		if err != nil {
			return err
		}
	}
	// Report incomplete qualifications too. The supervisor owns the final verdict and cleanup.
	return json.NewEncoder(output).Encode(result)
}

func runServiceSmoke(ctx context.Context, deadline time.Duration, endpoint, reader string, match func([]byte) bool) (*arrival.Trial, *arrival.Report, error) {
	origin := time.Now().Add(50 * time.Millisecond)
	group := arrival.NewGroup()
	var workers sync.WaitGroup
	var probe arrival.Trial
	var probeErr error
	workers.Go(func() {
		probe, probeErr = runLoadTrial(ctx, group, arrival.ProbeSmokeSchedule(), deadline, origin, endpoint, reader, match)
	})
	service, serviceErr := runLoadTrial(ctx, group, arrival.ServiceSmokeSchedule(), deadline, origin, endpoint, reader, match)
	workers.Wait()
	return &service, &probe.Report, errors.Join(serviceErr, probeErr)
}
