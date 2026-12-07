// Metadata execution commands bind explicit local workflow files to one credential snapshot.
package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/safeerr"
)

const metadataExecutionUsage = `usage: catalogctl metadata <apply|resume> [flags]
  apply:  --plan-file PATH --state-file PATH   frozen plan and NEW receipt
  resume: --state-file PATH                    ORIGINAL existing receipt only
  --base-url URL       original API origin (or CATALOG_REMOTE_BASE_URL)
  --token-file PATH    bearer file (or CATALOG_REMOTE_TOKEN_FILE)
                      otherwise CATALOG_REMOTE_TOKEN; no token argument
  --login-file PATH   human login file; excludes bearer sources
  --issuer-ca-file PATH issuer roots for login-file refresh
  --ca-file PATH      API TLS roots (or CATALOG_REMOTE_CA_FILE)
  --timeout DURATION  whole invocation deadline, default 2m, maximum 10m
Require private files and directories without symlink ancestors. Plan, receipt
and stable sibling receipt.lock must be distinct. Resume resolves the unchanged
plan relative to the receipt directory, never the current working directory.
Verify frozen ready/no-op bases without rebasing; no-ops have no keys or POSTs.
Execute sequentially and stop on refusal or uncertainty, without rollback.
Recover only original keys/bytes/ETags/times inside the conservative replay window;
never create another apply receipt to recover interrupted work. Pending/expired
commands require investigation, not automatic retry, polling or repair.
Print bounded JSON outcomes. Exit 0 requires complete verified work and successful
persistence/output. Preserve original evidence after any save or output failure.
Normal review, release and publication remain separate; artwork is unsupported.
HTTPS is required except for literal loopback IPs. Redirects are refused.
`

type metadataExecutionOptions struct {
	remote    remoteOptions
	planFile  string
	stateFile string
	resume    bool
}

// parseMetadataExecution accepts frozen apply inputs or the original receipt alone for resume.
func parseMetadataExecution(arguments []string, getenv func(string) string) (metadataExecutionOptions, error) {
	var options metadataExecutionOptions
	fail := safeerr.New("metadata: use apply --plan-file PATH --state-file PATH or resume --state-file PATH; see --help")
	if len(arguments) == 0 || (arguments[0] != "apply" && arguments[0] != "resume") {
		return options, fail
	}
	options.resume = arguments[0] == "resume"
	flags := flag.NewFlagSet("metadata "+arguments[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if !options.resume {
		flags.StringVar(&options.planFile, "plan-file", "", "unchanged private frozen plan")
	}
	flags.StringVar(&options.stateFile, "state-file", "", "original private progress receipt")
	flags.StringVar(&options.remote.baseURL, "base-url", getenv("CATALOG_REMOTE_BASE_URL"), "API origin")
	flags.StringVar(&options.remote.tokenFile, "token-file", getenv("CATALOG_REMOTE_TOKEN_FILE"), "bearer token file")
	flags.StringVar(&options.remote.loginFile, "login-file", "", "human login file")
	flags.StringVar(&options.remote.issuerCAFile, "issuer-ca-file", "", "issuer roots")
	flags.StringVar(&options.remote.caFile, "ca-file", getenv("CATALOG_REMOTE_CA_FILE"), "API roots")
	flags.DurationVar(&options.remote.timeout, "timeout", 2*time.Minute, "whole invocation deadline")
	if err := flags.Parse(arguments[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return options, flag.ErrHelp
		}
		return options, fail
	}
	if flags.NArg() != 0 || options.stateFile == "" || !options.resume && options.planFile == "" || options.remote.timeout <= 0 || options.remote.timeout > 10*time.Minute {
		return options, fail
	}
	if err := selectRemoteCredentials(&options.remote, getenv); err != nil {
		return options, err
	}
	options.remote.maxResponseBytes = metadataMaxResponseBytes
	return options, nil
}

// runMetadataExecution owns the stable lock through preparation, sequential execution and bounded output.
// Output failure never causes replay or deletion; all recovery uses the original on-disk evidence.
func runMetadataExecution(ctx context.Context, arguments []string, output io.Writer) error {
	options, err := parseMetadataExecution(arguments, os.Getenv)
	if errors.Is(err, flag.ErrHelp) {
		return writeMetadataOutput(output, []byte(metadataExecutionUsage))
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, options.remote.timeout)
	defer cancel()
	if err = metadataContextError(ctx); err != nil {
		return err
	}
	state, err := openMetadataState(options.stateFile, options.planFile, options.resume)
	if err != nil {
		return err
	}
	defer state.close()
	var plan metadataPlanFile
	var receipt metadataReceipt
	if options.resume {
		receipt, plan, err = state.load()
	} else {
		plan, err = readMetadataPlanFile(state.planPath)
		if err == nil {
			var reference string
			reference, err = filepath.Rel(state.directory.path, state.planPath)
			if err == nil {
				receipt, err = newMetadataReceipt(plan, reference)
			}
		}
	}
	if err != nil {
		return err
	}
	report := newMetadataExecutionReport(plan, receipt)
	finish := func(result error) error {
		if result == nil && ctx.Err() != nil {
			report.Stop = &metadataExecutionStop{ReasonCode: metadataStopReason(ctx, "CANCELLED")}
			result = metadataContextError(ctx)
		}
		raw, err := encodeMetadataExecutionReport(report)
		if err != nil {
			return err
		}
		if err = writeMetadataOutput(output, raw); err != nil {
			return safeerr.New("metadata: cannot write execution report; preserve the original receipt and do not repeat apply")
		}
		return result
	}
	if !options.resume {
		if err = state.save(ctx, receipt, plan); err != nil {
			report.Stop = &metadataExecutionStop{ReasonCode: metadataStopReason(ctx, "PERSISTENCE_FAILED")}
			for i := range report.Items {
				report.Items[i].CommandState = ""
			}
			return finish(err)
		}
	}
	session, err := newRemoteSession(ctx, options.remote)
	if err != nil {
		report.Stop = &metadataExecutionStop{ReasonCode: metadataStopReason(ctx, "SESSION_REFUSED")}
		return finish(err)
	}
	defer session.close()
	report, err = executeMetadata(ctx, session, plan, &receipt, state)
	return finish(err)
}
