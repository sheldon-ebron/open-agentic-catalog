# Discover a Catalog publication in Backstage

Add the optional provider to an existing Backstage Software Catalog. It reads one anonymous Catalog publication and displays published Agents, MCP Servers, Skills and Plugins as standard Backstage Components. Backstage controls access to the Components and assigns the owner you configure.

Configure an [anonymous discovery host](../../documentation/src/content/docs/reference/configuration.mdx#discovery-host-configuration). Follow the [publication guide](../../documentation/src/content/docs/guides/publishing.mdx) to select the releases and activate a snapshot for that host. Backstage reads the active Agentic Resource Discovery (ARD) manifest at `GET /.well-known/ard.json`. The provider copies the title and plain description with annotations for the exact AIR identifier, version when present, media type and source.

## Add the provider to your Backstage application

The example is qualified with Backstage v1.57.4 and Node 24.22.3. Make `@backstage/backend-plugin-api`, `@backstage/catalog-model` and `@backstage/plugin-catalog-node` direct dependencies of your backend package. Use the versions from your Backstage release.

1. Obtain the SDK tarball using the [JavaScript/TypeScript SDK guide](../../sdk/typescript/README.md#install-the-sdk). Add it as a production dependency of your Backstage backend package. Use a relative path inside your Backstage project and update the lockfile.
2. Copy the [provider source](module.ts) to `packages/backend/src/open-agentic-catalog.ts`. Register it beside the Catalog backend plugin, before `backend.start()` in `packages/backend/src/index.ts`.

   ```ts
   backend.add(import('./open-agentic-catalog'));
   ```

3. If you validate configuration against a schema, copy the [configuration declaration](config.d.ts) to `packages/backend/config.d.ts`. Set `"configSchema": "config.d.ts"` in `packages/backend/package.json`, or merge the declaration into your [existing schema](https://backstage.io/docs/conf/defining/).
4. Add the following settings to your backend configuration. Reserve the namespace for this provider. Use the full reference of an existing Backstage Group or User. Keep `id` stable across refreshes and restarts.

```yaml
catalog:
  providers:
    openAgenticCatalog:
      id: published-catalog
      origin: https://discovery.example.com
      namespace: published-agents
      owner: group:default/platform-team
      frequencySeconds: 300
      timeoutSeconds: 30
```

Set `origin` to the exact HTTPS discovery host and port without a path. For a private certificate authority (CA), mount the trust bundle and set `NODE_EXTRA_CA_CERTS` to its path before Backstage starts. `frequencySeconds` accepts integer seconds from 1 to 86,400. `timeoutSeconds` accepts integer seconds from 1 to 120.

At startup, the provider checks the owner reference against Backstage's default naming rules. Verify separately that the Group or User exists in your Software Catalog.

Build and deploy your [Backstage backend image](https://backstage.io/docs/deployment/docker/) with your existing authentication and storage. If you use a local SDK tarball, copy it into the image build before the dependency installation step. Keep it at the path recorded by the backend package. For Backstage's skeleton-based build, copy it separately because the skeleton contains package manifests.

### Deploy to an existing Minikube cluster

Use the HTTPS discovery origin reachable from the Backstage pod. Keep the hostname in Catalog's `CATALOG_DISCOVERY_HOSTS` and the scheme and port in `CATALOG_PUBLIC_BASE_URL` aligned with that origin. If a local proxy serves discovery, preserve the discovery hostname when forwarding to Catalog. Mount the private CA in the Backstage pod when the origin requires it.

Load the locally built image into the profile that runs Backstage. Replace the profile and image tag with your local values.

```sh
minikube --profile backstage-dev image load --daemon=true backstage-catalog-example:dev
```

Set that tag and `imagePullPolicy: Never` on the Backstage container in your local Deployment. Apply your updated Backstage configuration and Deployment to the same profile. Check the rollout, then open the portal as usual. Use a fresh tag for each local rebuild so the Deployment selects the new image.

## Find and diagnose imported entries

Open the Backstage Software Catalog. Choose **Component** and filter to your reserved namespace. Select **All** if the ownership filter hides entries owned by another team. Open a Component to see its description and owner. Backstage's Catalog API exposes the `identifier`, `version`, `format` and `source` annotations under `open-agentic-catalog.github.io/`.

Each refresh makes at most one anonymous request for the complete manifest. It accepts up to 16 MiB and 1,000 resource entries plus the Registry self-entry. It skips entry URLs and JSON-LD context lookups. Backstage processes each accepted replacement asynchronously. A new release keeps the same Component reference for the source origin and AIR identifier.

The provider checks visible ownership claims before submitting a replacement. A competing provider can claim a reference between that check and submission. Reserve the namespace exclusively for this provider.

An unavailable source, a `404` response, an invalid manifest or a visible ownership conflict preserves the last successful set. A malformed AIR identifier in any entry prevents the entire refresh. Only a valid Registry-only publication clears the provider's set during refresh.

Check the logs for the time of the last `Catalog publication submitted` entry and any later failures. For a `404`, verify the configured discovery origin and check whether it has an active publication. If the provider reports a successful submission, check Backstage's processing status for the affected Component.

## Remove or move the provider

Remove `catalog.providers.openAgenticCatalog` and restart Backstage. Its default orphan-provider policy removes this provider's entries and preserves unrelated entries. `catalog.orphanProviderStrategy: keep` retains the old entries. Verify the intended cleanup before enabling the provider with a different origin or namespace, or reusing its ID.

## Verify in a local container with Minikube

Prepare the [Minikube tools and images](../../documentation/src/content/docs/operations/deployment.mdx#maintained-local-minikube-verification). From the Catalog repository root, install the TypeScript SDK tooling once, then run the qualification.

```sh
make sdk-tools-install SDK_LANGUAGE=typescript
make test-minikube-backstage
```

The target builds a Backstage image with the packaged SDK. It tests live Helm publication, the stock portal, refresh and removal, and a replay of a published Plugin manifest. The test removes its Minikube profile and fixtures on exit. For image-only builds and test evidence, see [`test/interoperability/backstage/README.md`](../../test/interoperability/backstage/README.md) in the repository.
