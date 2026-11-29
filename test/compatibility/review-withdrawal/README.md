# Review withdrawal and the released v1 readers

These offline probes answer one question: can an operator enable author withdrawal while clients built for v0.1.2 continue to read shared review and audit history? They exercise the published crate and verifier. Run them when reconsidering [the compatibility decision](../../../documentation/src/content/docs/architecture/decisions/0026-pending-review-withdrawal.md).

The review detail and queue in `review-v1.json` came from the published v0.1.2 `catalogd` using its in-memory development configuration. The released `catalogctl seed-demo --sample-set minimal` supplied the pending submission. After an independent rejection, the reviewer read the submission by ID and the queue with its Listing ID and `state=rejected`. The queue includes the submitted display name and identifier. The exact read includes namespace and concurrency fields.

The audit exports contain two synthetic events for one submission. In `export-v1.json` the author submits it at 10:01 UTC and an independent reviewer rejects it at 10:02 UTC. In `withdrawal-export-v1.json` the original author withdraws it. Both cover 10:00 to 11:00 UTC with no action filter. Their event arrays use the exact v1 encoding. Reformatting an array invalidates the file.

## Reproduce on Linux AMD64

From the repository root, use a checkout containing the `v0.1.2` tag. The following example downloads two public release assets and checks their published digests. Existing copies can be placed in the working directory instead.

```sh
mkdir -p output
work=$(mktemp -d "$PWD/output/review-compat-XXXXXX")
probe="$PWD/test/compatibility/review-withdrawal"
gh release download v0.1.2 --repo open-agentic-catalog/open-agentic-catalog \
  --pattern catalogctl-0.1.2-linux-amd64.tar.gz \
  --pattern open-agentic-catalog-0.1.2.crate --dir "$work"
(
  cd "$work" || exit 1
  sha256sum -c <<'SUMS'
d700a8ffe93e143b710e4a40a719e41b7c79614fa25cb6f1b0844c90ff64a005  catalogctl-0.1.2-linux-amd64.tar.gz
d611287ee0412309721fe933e2268bc987f5a42f02cf51a60a7cbaf95ac44f47  open-agentic-catalog-0.1.2.crate
SUMS
)
```

After both checks pass, run the verifier. It accepts the original export and a copy rewritten with the supported `review_submission.request_changes` action. Using the same encoding and digest calculation, it rejects the proposed withdrawal action, both with the original reviewer and with the author as the actor.

```sh
tar -xzf "$work/catalogctl-0.1.2-linux-amd64.tar.gz" -C "$work"
python3 "$probe/verify_export.py" "$work/catalogctl"
```

Use Cargo with Rust 1.88 or newer and the consumer lockfile from the release. The path dependency below points to the extracted crate. Cargo can run with `--frozen` if its locked dependencies are already cached.

```sh
tar -xzf "$work/open-agentic-catalog-0.1.2.crate" -C "$work"
git archive v0.1.2 test/sdk/rust/consumer/Cargo.toml test/sdk/rust/consumer/Cargo.lock | tar -x -C "$work"
consumer="$work/test/sdk/rust/consumer"
mkdir -p "$work/sdk" "$consumer/src"
ln -s ../open-agentic-catalog-0.1.2 "$work/sdk/rust"
cp "$probe/released.rs" "$consumer/src/main.rs"
cargo run --locked --manifest-path "$consumer/Cargo.toml" -- "$probe"
```

The original review detail, queue, audit page and export must pass. The Rust checks require a decoding error naming the changed state, field or action. The CLI gives a generic verification error. The action-only control isolates that change, and the second refusal confirms the result for an author-attributed withdrawal.

For current API behavior, run `make test-functional-oidc` for the submitter's scope, stale evidence, original receipt and revocation. Run `make test-functional-default-off` for byte-for-byte replay of a retained audit export with its original key. Both targets create and remove their own Compose fixtures.
