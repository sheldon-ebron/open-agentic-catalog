# Backstage publication qualification

Run `make sdk-tools-install SDK_LANGUAGE=typescript` once, then `make test-minikube-backstage` with the [standard Minikube inputs](../../minikube/README.md). The target packages the SDK, builds this fixture container with the [example module](../../../examples/backstage-catalog-provider/README.md), and uses one invocation-owned Minikube profile. The npm lock belongs to this fixture. The build inserts the SDK archive from the current Catalog checkout after verifying the SDK package manifest. The stock Catalog frontend is built with Backstage's CLI. Native SQLite is built and run with the same Node release.

The module unit tests run during the fixture image build. They use synthetic inputs and a fake transport to check what the provider publishes, skips or refuses. The test command requires 100% line, branch and function coverage for the compiled provider module.

The cluster test verifies the running image, authenticated Backstage API reads and the stock portal using the installed SDK Chromium. It checks private CA admission, redirect refusal, streamed response and inventory limits, and retained entries after invalid or unavailable responses. A stalled HTTPS responder records when native scheduler cancellation and the configured deadline close the connection. The test also checks that the provider skips an entry URL and that Backstage applies both removal policies to retained entries.

The live publication comes from the Helm-installed Catalog. The Plugin phase replays the exact anonymous manifest captured by a local Catalog HTTP test. The browser allows only the owned loopback portal.

The fixture pins React Router 7 and overrides `websocket-driver`, `tar`, `mockttp` and `get-uri` while Backstage and its dependencies still request older affected versions. The `mockttp` override also pins `milliparsec` to a release eligible under the dependency cutoff. Review these pins when the owning dependency ranges change. Check the full lockfile, including development dependencies, and run `make test-minikube-backstage` before accepting a new graph. [WebSocket advisory](https://github.com/advisories/GHSA-v36f-rjg3-3v46), [tar advisory](https://github.com/advisories/GHSA-7c32-79xj-j3jp), [React Router advisory](https://github.com/advisories/GHSA-x8j4-g9rr-8j87), [GraphQL Tools advisory](https://github.com/advisories/GHSA-7mx3-vvmw-hjmv), [basic-ftp advisory](https://github.com/advisories/GHSA-c475-qrg2-pj4r).

For an image-only build, run `make sdk-package SDK_LANGUAGE=typescript` after installing the SDK tools. From the repository root, stage the image inputs and build the fixture. Choose an unused path under `output/` because the staging helper creates the build directory.

```sh
mkdir -p output
python3 -B test/interoperability/backstage/stage.py output/backstage-build
docker build -f output/backstage-build/Containerfile -t backstage-catalog-example:local output/backstage-build
```

The fixture mounts a runtime `app-config.yaml` at `/config/app-config.yaml` and its CA at `/config/ca.pem`. The qualification generates those inputs and the Backstage Service. The Backstage pod uses a dedicated persistent volume for SQLite. The fixture manifests set CPU, memory and ephemeral storage requests, plus memory and ephemeral storage limits. This synthetic guest-enabled image is for the local fixture. Integrate the module into your own Backstage image for a real deployment.

The supervisor checks the complete assertion list, running image identity, browser results, Plugin replay and connection closure evidence. A successful target prints the report after owned cleanup. The supervisor also collects diagnostics and cleans up after a failure. The browser and Plugin phases stay local after dependency acquisition.
