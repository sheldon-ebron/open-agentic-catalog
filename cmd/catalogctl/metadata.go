// Metadata commands coordinate frozen-plan preview and explicit receipt-backed execution.
package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/safeerr"
)

const metadataUsage = `usage: catalogctl metadata preview [flags]
       catalogctl metadata apply --plan-file PATH --state-file PATH [connection flags]
       catalogctl metadata resume --state-file PATH [connection flags]

Apply requires a new private receipt; resume requires that original receipt.
The receipt locates its unchanged plan relative to the receipt directory.
Execution is sequential and stops at the first refusal or uncertain command.
Original keys, request bodies, ETags and first-attempt times are never reset.
No-ops allocate no keys and are verified against their frozen base.
Apply/resume print bounded JSON outcomes; exit 0 means all selected work was
verified complete and required persistence/output succeeded. Review and release
remain separate. There is no rollback, automatic retry or automatic publication.
The timeout covers the whole invocation (default 2m, maximum 10m).

Preview flags and shared connection flags:
  --listing-id UUID       exact Listing UUID (repeatable)
  --selection-file PATH   {"format":1,"items":[{"listingId":"UUID"}]}
  --add-tag TEXT          scalar tag to add (repeatable)
  --add-category TEXT     scalar category to add (repeatable)
  --remove-tag TEXT       scalar tag to remove (repeatable)
  --remove-category TEXT  scalar category to remove (repeatable)
  --plan-file PATH        required JSON output file containing proposed edits
                          saved for review; never overwrites an existing file
  --base-url URL          API origin (or CATALOG_REMOTE_BASE_URL)
  --token-file PATH       bearer file (or CATALOG_REMOTE_TOKEN_FILE)
                          otherwise CATALOG_REMOTE_TOKEN; no token argument
  --login-file PATH       human login file; excludes bearer sources
  --issuer-ca-file PATH   issuer roots for login-file refresh
  --ca-file PATH          API TLS roots (or CATALOG_REMOTE_CA_FILE)
  --timeout DURATION      whole preview deadline, default 2m, maximum 10m
Select 1-16 distinct Listings using IDs or a selection file, never both.
Use add-only or remove-only corrections; repeat flags for separate terms.
Reads current candidates and saves a private plan; no API changes.
Selections containing reserved artwork are refused.
Save the plan in a private directory with no symbolic links in its path.
Prints JSON differences and the absolute saved-plan path.
HTTPS is required except for literal loopback IPs. Redirects are refused.

Example (API credentials set in the environment; replace UUID with a Listing ID):
  catalogctl metadata preview --base-url https://catalog.example \
    --listing-id UUID --add-tag orders --add-category operations \
    --plan-file ./private/metadata-plan.json
`

type metadataScalars []string

// String hides supplied scalar values from flag diagnostics.
func (v *metadataScalars) String() string { return "" }

// Set retains each occurrence as one scalar without comma or JSON parsing.
func (v *metadataScalars) Set(value string) error { *v = append(*v, value); return nil }

type metadataOptions struct {
	remote        remoteOptions
	listingIDs    []string
	selectionFile string
	planFile      string
	operation     metadataOperation
}

// parseMetadata validates preview-only inputs without filesystem or API work; help returns flag.ErrHelp.
func parseMetadata(arguments []string, getenv func(string) string) (metadataOptions, error) {
	var options metadataOptions
	if len(arguments) == 1 && (arguments[0] == "--help" || arguments[0] == "-h" || arguments[0] == "help") {
		return options, flag.ErrHelp
	}
	if len(arguments) == 0 || arguments[0] != "preview" {
		return options, safeerr.New("use catalogctl metadata preview; see --help")
	}
	flags := flag.NewFlagSet("metadata preview", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var ids, addTags, removeTags, addCategories, removeCategories metadataScalars
	flags.Var(&ids, "listing-id", "exact Listing UUID (repeatable)")
	flags.StringVar(&options.selectionFile, "selection-file", "", "format-1 explicit selection")
	flags.StringVar(&options.planFile, "plan-file", "", "new private plan")
	flags.Var(&addTags, "add-tag", "scalar term (repeatable)")
	flags.Var(&removeTags, "remove-tag", "scalar term (repeatable)")
	flags.Var(&addCategories, "add-category", "scalar term (repeatable)")
	flags.Var(&removeCategories, "remove-category", "scalar term (repeatable)")
	flags.StringVar(&options.remote.baseURL, "base-url", getenv("CATALOG_REMOTE_BASE_URL"), "API origin")
	flags.StringVar(&options.remote.tokenFile, "token-file", getenv("CATALOG_REMOTE_TOKEN_FILE"), "bearer token file")
	flags.StringVar(&options.remote.loginFile, "login-file", "", "human login file")
	flags.StringVar(&options.remote.issuerCAFile, "issuer-ca-file", "", "issuer roots")
	flags.StringVar(&options.remote.caFile, "ca-file", getenv("CATALOG_REMOTE_CA_FILE"), "API roots")
	flags.DurationVar(&options.remote.timeout, "timeout", 2*time.Minute, "whole-invocation deadline")
	if err := flags.Parse(arguments[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return options, flag.ErrHelp
		}
		return options, safeerr.New("metadata: invalid flags; see --help")
	}
	selectionFlag := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "selection-file" {
			selectionFlag = true
		}
	})
	if len(ids) > 0 && selectionFlag {
		return options, safeerr.New("metadata: selection forms exclude one another")
	}
	if flags.NArg() != 0 || options.planFile == "" || options.remote.timeout <= 0 || options.remote.timeout > 10*time.Minute || (len(ids) > 0) == (options.selectionFile != "") {
		return options, safeerr.New("metadata: require one selection form, --plan-file and a timeout greater than zero and at most 10m")
	}
	if len(ids) > 0 {
		var err error
		options.listingIDs, err = normalizeMetadataSelection(ids)
		if err != nil {
			return options, err
		}
	}
	var err error
	options.operation, err = normalizeMetadataOperation(addTags, removeTags, addCategories, removeCategories)
	if err != nil {
		return options, err
	}
	if err := selectRemoteCredentials(&options.remote, getenv); err != nil {
		return options, err
	}
	options.remote.maxResponseBytes = metadataMaxResponseBytes
	return options, nil
}

// metadataCommand owns signal cancellation and sends the bounded report to stdout.
func metadataCommand(arguments []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Deliver SIGPIPE here so a closed stdout reaches the report write-error path.
	brokenPipe := make(chan os.Signal, 1)
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	defer signal.Stop(brokenPipe)
	return runMetadata(ctx, arguments, os.Stdout)
}

// runMetadata dispatches preview or receipt-backed execution with one invocation deadline.
// Preview creates no API commands or keys. Persistence/output failures can leave
// complete private workflow files; callers must preserve and inspect the evidence.
func runMetadata(ctx context.Context, arguments []string, output io.Writer) error {
	if len(arguments) > 0 && (arguments[0] == "apply" || arguments[0] == "resume") {
		return runMetadataExecution(ctx, arguments, output)
	}
	options, err := parseMetadata(arguments, os.Getenv)
	if errors.Is(err, flag.ErrHelp) {
		return writeMetadataOutput(output, []byte(metadataUsage))
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, options.remote.timeout)
	defer cancel()
	if err := metadataContextError(ctx); err != nil {
		return err
	}
	if options.selectionFile != "" {
		raw, err := readMetadataSelection(options.selectionFile)
		if err != nil {
			return err
		}
		options.listingIDs, err = decodeMetadataSelection(raw)
		if err != nil {
			return err
		}
	}
	destination, err := openMetadataDestination(options.planFile)
	if err != nil {
		return err
	}
	defer destination.close()
	session, err := newRemoteSession(ctx, options.remote)
	if err != nil {
		return err
	}
	defer session.close()
	plan, err := previewMetadata(ctx, session, options.listingIDs, options.operation)
	if err != nil {
		return err
	}
	raw, err := encodeMetadataPlan(plan)
	if err != nil {
		return err
	}
	frozen, err := decodeMetadataPlan(raw)
	if err != nil {
		return err
	}
	summary, err := encodeMetadataPreview(frozen.Plan, filepath.Join(destination.directory.path, destination.name))
	if err != nil {
		return err
	}
	if err := destination.save(ctx, raw); err != nil {
		return err
	}
	if err := metadataContextError(ctx); err != nil {
		return err
	}
	// Output failure never removes a completed plan or repeats API work.
	return writeMetadataOutput(output, summary)
}

// writeMetadataOutput reports short writes safely without removing a published plan or repeating work.
func writeMetadataOutput(output io.Writer, raw []byte) error {
	n, err := output.Write(raw)
	if err == nil && n != len(raw) {
		err = io.ErrShortWrite
	}
	return safeerr.Wrap(err, "metadata: cannot write output; any completed plan remains at its destination")
}
