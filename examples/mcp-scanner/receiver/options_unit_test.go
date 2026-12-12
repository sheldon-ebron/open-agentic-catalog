package main

import (
	"slices"
	"testing"
	"time"
)

func receiverArgs(command string) []string {
	return []string{command, "--origin", "https://catalog.example.test", "--tenant", tenant,
		"--config-file", "mapping.json", "--database-file", "receiver.dsn"}
}

func requireOptionError(t *testing.T, args []string, code string) {
	t.Helper()
	if _, err := parseOptions(args); err == nil || err.Error() != code {
		t.Fatalf("parseOptions(%q) error = %v, want %s", args, err, code)
	}
}

func TestParseOptionsRequiredInputs(t *testing.T) {
	reports := []string{"--reports-dir", "reports"}
	reader := []string{"--token-file", "catalog.token"}
	scanner := []string{"--scanner-python", "/tools/python", "--scanner-runner", "/tools/runner.py"}
	listener := []string{"--signer-file", "signer.json", "--tls-cert", "cert.pem", "--tls-key", "key.pem"}
	missing := map[string]string{
		"--origin":         "invalid_catalog_origin",
		"--tenant":         "invalid_receiver_inputs",
		"--config-file":    "invalid_receiver_inputs",
		"--database-file":  "invalid_receiver_inputs",
		"--reports-dir":    "reports_directory_required",
		"--token-file":     "catalog_token_required",
		"--scanner-python": "explicit_scanner_paths_required",
		"--scanner-runner": "explicit_scanner_paths_required",
		"--signer-file":    "receiver_tls_and_signer_required",
		"--tls-cert":       "receiver_tls_and_signer_required",
		"--tls-key":        "receiver_tls_and_signer_required",
	}
	for _, tc := range []struct {
		command string
		extra   []string
	}{
		{"init", nil},
		{"render", reports},
		{"reconcile", slices.Concat(reports, reader)},
		{"process", slices.Concat(reports, reader, scanner)},
		{"serve", slices.Concat(reports, reader, scanner, listener)},
	} {
		t.Run(tc.command, func(t *testing.T) {
			args := slices.Concat(receiverArgs(tc.command), tc.extra)
			got, err := parseOptions(args)
			if err != nil || got.command != tc.command {
				t.Fatalf("minimal command = %q, %v", got.command, err)
			}
			// Remove one flag and value at a time from the valid command.
			for i := 1; i < len(args); i += 2 {
				t.Run("without"+args[i], func(t *testing.T) {
					requireOptionError(t, slices.Concat(args[:i], args[i+2:]), missing[args[i]])
				})
			}
		})
	}
}

func TestParseOptionsServeBindingsAndDefaults(t *testing.T) {
	args := append(receiverArgs("serve"), "--reports-dir", "reports", "--token-file", "catalog.token",
		"--catalog-ca-file", "catalog-ca.pem", "--signer-file", "signer.json",
		"--tls-cert", "cert.pem", "--tls-key", "key.pem",
		"--scanner-python", "/tools/python", "--scanner-runner", "/tools/runner.py")
	want := options{
		command: "serve", origin: "https://catalog.example.test", tenant: tenant,
		config: "mapping.json", db: "receiver.dsn", output: "reports",
		token: "catalog.token", ca: "catalog-ca.pem", signer: "signer.json",
		cert: "cert.pem", key: "key.pem", listen: "127.0.0.1:9444",
		python: "/tools/python", runner: "/tools/runner.py",
		capacity: 1000, retention: 24 * time.Hour, poll: 5 * time.Second, reconcile: time.Minute,
	}
	if got, err := parseOptions(args); err != nil || got != want {
		t.Fatalf("serve options = %+v, %v, want %+v", got, err, want)
	}
	requireOptionError(t, append(args, "--listen", "127.0.0.1"), "invalid_listener")
	want.listen = "[::1]:9443"
	if got, err := parseOptions(append(args, "--listen", want.listen)); err != nil || got != want {
		t.Fatalf("custom listener = %q, %v, want %q", got.listen, err, want.listen)
	}
}

func TestParseOptionsBounds(t *testing.T) {
	for _, tc := range []struct {
		flags     []string
		capacity  int
		retention time.Duration
		poll      time.Duration
		reconcile time.Duration
	}{
		{[]string{"--capacity=1", "--retention=1m", "--poll-interval=1s", "--reconcile-interval=5s"},
			1, time.Minute, time.Second, 5 * time.Second},
		{[]string{"--capacity=10000", "--retention=720h", "--poll-interval=1m", "--reconcile-interval=24h"},
			10000, 30 * 24 * time.Hour, time.Minute, 24 * time.Hour},
	} {
		got, err := parseOptions(append(receiverArgs("init"), tc.flags...))
		if err != nil || got.capacity != tc.capacity || got.retention != tc.retention ||
			got.poll != tc.poll || got.reconcile != tc.reconcile {
			t.Fatalf("limits for %q = %+v, %v", tc.flags, got, err)
		}
	}
	for _, flag := range []string{
		"--capacity=0", "--capacity=10001",
		"--retention=59s", "--retention=720h1ns",
		"--poll-interval=999ms", "--poll-interval=1m1ns",
		"--reconcile-interval=4999ms", "--reconcile-interval=24h1ns",
	} {
		requireOptionError(t, append(receiverArgs("init"), flag), "invalid_receiver_inputs")
	}
}

func TestParseOptionsInvalidInputs(t *testing.T) {
	requireOptionError(t, nil, "select_receiver_command")
	requireOptionError(t, receiverArgs("scan"), "invalid_receiver_command")
	for _, arg := range []string{"--unknown", "trailing", "--capacity=invalid", "--retention=1"} {
		requireOptionError(t, append(receiverArgs("init"), arg), "invalid_receiver_inputs")
	}
	args := receiverArgs("init")
	args[slices.Index(args, "--tenant")+1] = "not-a-uuid"
	requireOptionError(t, args, "invalid_receiver_inputs")
	for _, flag := range []string{"--scanner-python", "--scanner-runner"} {
		args := append(receiverArgs("process"), "--reports-dir", "reports", "--token-file", "catalog.token",
			"--scanner-python", "/tools/python", "--scanner-runner", "/tools/runner.py")
		args[slices.Index(args, flag)+1] = "relative/path"
		requireOptionError(t, args, "explicit_scanner_paths_required")
	}
}

func TestParseOptionsLoopbackHTTPRequiresOptIn(t *testing.T) {
	args := receiverArgs("init")
	origin := slices.Index(args, "--origin") + 1
	args[origin] = "http://127.0.0.1:8080"
	requireOptionError(t, args, "invalid_catalog_origin")
	args = append(args, "--allow-loopback-http")
	if got, err := parseOptions(args); err != nil || !got.loopback || got.origin != args[origin] {
		t.Fatalf("loopback origin = %q, enabled = %v, error = %v", got.origin, got.loopback, err)
	}
	for _, address := range []string{"http://localhost:8080", "http://192.0.2.1:8080", "https://catalog.example.test/api"} {
		args[origin] = address
		requireOptionError(t, args, "invalid_catalog_origin")
	}
}
