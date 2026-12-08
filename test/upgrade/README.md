# Supported-release upgrade drills

These drills upgrade data created by the supported release in disposable Compose and Minikube deployments. The released CLI reads the retained record before the upgrade. Both the released and candidate CLIs read it afterward. The drills bind both well-known manifests to the retained release and compare their exact bytes and ETags across the upgrade. They also keep the private draft out of discovery and verify a new write.

On native Linux AMD64, obtain the released artifacts using the [supported-release testing guide](../../documentation/src/content/docs/contributing/testing.md#upgrade-from-the-supported-v012-release). Run `make prepare-release-upgrade` once to verify those artifacts and build the candidate. Set `RELEASE_UPGRADE_INPUTS` to the printed absolute path. Run `make test-release-upgrade` for Compose, then `make test-minikube-release-upgrade` for Helm on Minikube with the same input file.

Each drill copies its admitted input metadata into its run directory under `output/release-upgrade/`. Require a successful exit and `status: passed` with `stage: complete` in each `verification.json`. The `admittedInputsSha256` values must match. The Compose `compose/report.json` and Minikube `helm.json` show individual checks and cleanup results.

Follow the testing guide for report interpretation and cleanup. Use the [compatibility checks](../compatibility/README.md) to compare migration, API, and chart sources with the release tag.
