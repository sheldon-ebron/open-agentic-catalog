"""Live Catalog publication lifecycle and genuine Plugin replay in an owned cluster."""

from contextlib import contextmanager
import copy
from datetime import datetime, timezone
from functools import partial
import hashlib
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
from string import Template
import sys
import time
import urllib.request

ROOT = Path(__file__).resolve().parents[3]
FIXTURE = Path(__file__).resolve().parent
sys.path[:0] = [str(ROOT / "test/functional"), str(ROOT / "test/sdk")]
from http_client import fixture_tls_context  # noqa: E402
from journeys import header  # noqa: E402
from minikube_peers import ClusterPeer  # noqa: E402
from peers import HostClient, mutate  # noqa: E402
import typescript_runner  # noqa: E402

ANNOTATION = "open-agentic-catalog.github.io/"
TEAM = "group:default/catalog-team"
TASK_ID = "open-agentic-catalog:publication"
TASK_ENDPOINT = "/api/catalog/.backstage/scheduler/v1/tasks"
REFRESH_TIMEOUT_SECONDS = 15
ENTRY_PROBE_ID = "urn:air:catalog.example.com:backstage:entry-url-check"


def now():
    return datetime.now(timezone.utc).isoformat()


def wait(label, predicate, timeout=60):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = predicate()
        if result is not None and result is not False:
            return result
        time.sleep(2)
    raise AssertionError("Timed out waiting for " + label)


def object_of(kind, name, **fields):
    return {
        "apiVersion": "apps/v1" if kind == "Deployment" else "v1",
        "kind": kind,
        "metadata": {"name": name},
        **fields,
    }


def retire(instance, item):
    route = "/api/v1/listing-releases/" + item["release"]["id"]
    _, headers = instance.publisher_client.request("GET", route)
    mutate(
        instance.publisher_client,
        route + ":retire",
        {"reason": "Owned Backstage fixture withdrawal"},
        etag=header(headers, "ETag"),
    )


class Campaign:
    def __init__(self, config):
        self.config = config
        os.environ["CATALOG_FUNCTIONAL_CONTRACT_DRIVER"] = config["validator"]
        self.profile = config["profile"]
        assert self.profile.startswith("open-agentic-catalog-backstage-")
        assert (
            config["namespace"] == "open-agentic-catalog-e2e"
            and config["kubeconfig"] == os.environ["KUBECONFIG"]
        )
        self.image = config["image"]
        assert self.image == "oac-minikube-backstage:" + self.profile.rsplit("-", 1)[-1]
        self.command = [
            config["kubectl"],
            "--kubeconfig",
            config["kubeconfig"],
            "--context",
            self.profile,
            "-n",
            config["namespace"],
        ]
        self.token = secrets.token_hex(32)
        self.origin = config["source"]
        self.assertions = []
        self.report = {"source": self.origin, "assertions": self.assertions}
        self.client = HostClient(
            config["frontend"],
            host=config["host"] + ":8443",
            ssl_context=fixture_tls_context(config["ca"]),
        )
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            self.port = listener.getsockname()[1]
        self.ui = f"http://127.0.0.1:{self.port}"

    def kube(self, *args, data=None, timeout=30):
        result = subprocess.run(
            [*self.command, *args],
            input=data,
            text=True,
            capture_output=True,
            timeout=timeout,
        )
        if result.returncode:
            message = result.stderr.replace(self.token, "[redacted]")
            raise RuntimeError(f"kubectl {args[0]} failed: {message}")
        return result.stdout

    def apply(self, *objects):
        self.kube(
            "apply",
            "-f",
            "-",
            data=json.dumps({"apiVersion": "v1", "kind": "List", "items": objects}),
        )

    def node(self, source, *args):
        return self.kube(
            "exec",
            "deploy/oac-backstage",
            "--",
            "node",
            "--input-type=module",
            "-e",
            source,
            *args,
        )

    def settings(self, enabled, orphan_strategy=None):
        backend = {
            "baseUrl": self.ui,
            "auth": {
                "externalAccess": [
                    {
                        "type": "static",
                        "options": {
                            "token": "${BACKSTAGE_TEST_TOKEN}",
                            "subject": "fixture-catalog-reader",
                        },
                        "accessRestrictions": [{"plugin": "catalog"}],
                    }
                ]
            },
        }
        config = {"app": {"baseUrl": self.ui}, "backend": backend}
        if enabled:
            config["catalog"] = {
                "providers": {
                    "openAgenticCatalog": {
                        "id": "publication",
                        "origin": self.origin,
                        "namespace": "oac-example",
                        "owner": TEAM,
                        "frequencySeconds": 4,
                        "timeoutSeconds": REFRESH_TIMEOUT_SECONDS,
                    }
                }
            }
        if orphan_strategy is not None:
            config.setdefault("catalog", {})["orphanProviderStrategy"] = orphan_strategy
        return object_of(
            "ConfigMap",
            "backstage-config",
            data={
                "app-config.yaml": json.dumps(config),
                "ca.pem": Path(self.config["ca"]).read_text(),
            },
        )

    def deploy(self):
        self.apply(
            object_of("Secret", "backstage-access", stringData={"token": self.token}),
            self.settings(True),
        )
        workload = Template((FIXTURE / "workload.yaml").read_text()).substitute(
            image=self.image
        )
        self.kube("apply", "-f", "-", data=workload)
        return self.ready()

    def ready(self):
        self.kube(
            "rollout",
            "status",
            "deployment/oac-backstage",
            "--timeout=110s",
            timeout=120,
        )
        pods = json.loads(
            self.kube("get", "pods", "-l", "app=oac-backstage", "-o", "json")
        )["items"]
        (pod,) = [
            item for item in pods if not item["metadata"].get("deletionTimestamp")
        ]
        assert pod["spec"]["containers"][0]["image"] == self.image
        image = pod["status"]["containerStatuses"][0]["imageID"]
        assert image.endswith(self.config["imageID"]), (image, self.config["imageID"])
        self.report["imageID"] = image
        return pod["metadata"]["uid"]

    def backstage_request(self, path, *, method="GET", authorize=True):
        raw = json.loads(
            self.node(
                """
const [path, method, authorize] = process.argv.slice(1);
const response = await fetch('http://127.0.0.1:7007' + path, {
  method,
  headers: authorize === 'yes' ? {authorization: 'Bearer ' + process.env.BACKSTAGE_TEST_TOKEN} : {},
  signal: AbortSignal.timeout(4000),
});
const body = await response.text();
console.log(JSON.stringify({status: response.status, data: response.ok && body ? JSON.parse(body) : null}));
""",
                path,
                method,
                "yes" if authorize else "no",
            )
        )
        return raw["status"], raw["data"]

    def native_items(self, authorize=True):
        status, items = self.backstage_request(
            "/api/catalog/entities", authorize=authorize
        )
        assert status == (200 if authorize else 401), status
        return items

    def assert_scheduler(self, enabled):
        status, result = self.backstage_request(TASK_ENDPOINT)
        assert status == 200, status
        tasks = [task for task in result["tasks"] if task["taskId"] == TASK_ID]
        if enabled:
            (task,) = tasks
            assert task["scope"] == "global"
            assert task["settings"]["cadence"] == "PT4S"
            assert (
                task["settings"]["timeoutAfterDuration"]
                == f"PT{REFRESH_TIMEOUT_SECONDS}S"
            )
        else:
            assert tasks == []

    def rows(self):
        key = ANNOTATION + "identifier"
        components = [
            (row["metadata"]["annotations"][key], row)
            for row in self.native_items()
            if key in row["metadata"].get("annotations", {})
        ]
        rows = dict(components)
        assert len(rows) == len(components), "Duplicate Catalog identifier in Backstage"
        return rows

    def independent_component(self):
        return next(
            (
                row
                for row in self.native_items()
                if row["metadata"]["name"] == "independent-component"
            ),
            None,
        )

    def expect_members(self, identifiers):
        return wait(
            "exact Backstage membership",
            lambda: observed if set(observed := self.rows()) == identifiers else None,
        )

    def assert_metadata(self, row, entry):
        metadata = row["metadata"]
        assert row["kind"] == "Component" and metadata["namespace"] == "oac-example"
        assert (metadata["title"], row["spec"]["owner"]) == (entry["displayName"], TEAM)
        assert any(
            rel["type"] == "ownedBy" and rel["targetRef"] == TEAM
            for rel in row["relations"]
        )
        expected = {
            "identifier": entry["identifier"],
            "source": self.origin,
            "format": entry["type"],
            "version": entry["version"],
        }
        actual = {
            key.removeprefix(ANNOTATION): value
            for key, value in metadata["annotations"].items()
            if key.startswith(ANNOTATION)
        }
        assert actual == expected

    def saw(self, message, *, since=None, **facts):
        args = ["logs", "deploy/oac-backstage", "--tail=180"]
        if since:
            args.extend(("--since-time", since))
        output = self.kube(*args)
        return any(
            row.get("message") == message
            and all(row.get(key) == value for key, value in facts.items())
            for line in output.splitlines()
            if line.startswith("{")
            for row in [json.loads(line)]
        )

    def source_stats(self, mode):
        stats = json.loads(
            self.node(
                """
try {
  const response = await fetch(process.argv[1] + '/stats', {signal: AbortSignal.timeout(4000)});
  console.log(JSON.stringify(response.ok ? await response.json() : null));
} catch {
  console.log('null');
}
""",
                self.origin,
            )
        )
        return stats if stats and stats["mode"] == mode else None

    def wait_source(self, mode, predicate):
        stats = wait(
            mode + " source activity",
            lambda: (
                observed
                if (observed := self.source_stats(mode)) and predicate(observed)
                else None
            ),
        )
        assert stats["rejected"] == 0, stats
        return stats

    def browser(self, entries, absent):
        stamp = typescript_runner.installed()
        config = json.dumps(
            {
                "origin": self.ui,
                "absent": absent,
                "components": [
                    {"title": entry["displayName"], "description": entry["description"]}
                    for entry in entries
                ],
            }
        )
        forward = subprocess.Popen(
            [
                *self.command,
                "port-forward",
                "--address=127.0.0.1",
                "service/oac-backstage",
                f"{self.port}:7007",
            ],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
        )
        try:

            def reachable():
                if forward.poll() is not None:
                    raise RuntimeError(
                        "Backstage port-forward exited: " + forward.stderr.read()
                    )
                try:
                    with urllib.request.urlopen(
                        self.ui + "/.backstage/health/v1/readiness", timeout=2
                    ) as response:
                        return response.status == 200
                except OSError:
                    return False

            wait("loopback Backstage port-forward", reachable, timeout=20)
            result = subprocess.run(
                [stamp["node"], str(FIXTURE / "browser.mjs")],
                input=config,
                cwd=ROOT,
                text=True,
                env=typescript_runner.environment(),
                capture_output=True,
                timeout=115,
            )
            if result.returncode:
                raise RuntimeError("Backstage browser fixture failed: " + result.stderr)
            return json.loads(result.stdout)
        finally:
            forward.terminate()
            try:
                forward.communicate(timeout=6)
            except subprocess.TimeoutExpired:
                forward.kill()
                forward.communicate(timeout=6)

    def create_sources(self, plugin_manifest):
        self.apply(
            object_of(
                "ConfigMap",
                "backstage-sources",
                data={
                    "source.mjs": (FIXTURE / "source.mjs").read_text(),
                    "plugin.json": plugin_manifest,
                },
            )
        )
        template = Template((FIXTURE / "source-pod.yaml").read_text())
        modes = (
            "malformed",
            "unavailable",
            "redirect",
            "oversized",
            "duplicate",
            "missing-registry",
            "invalid-registry",
            "invalid-resource",
            "entry-limit",
            "stalled",
            "entry-url",
            "plugin",
        )
        pods = "---\n".join(
            template.substitute(image=self.image, mode=mode) for mode in modes
        )
        self.kube("apply", "-f", "-", data=pods)
        self.kube(
            "wait",
            *["pod/backstage-source-" + mode for mode in modes],
            "--for=condition=Ready",
            "--timeout=35s",
            timeout=40,
        )

    @contextmanager
    def source(self, mode):
        original = json.loads(self.kube("get", "service/peer-b", "-o", "json"))["spec"][
            "selector"
        ]
        assert original

        def move(selector):
            self.kube(
                "patch",
                "service/peer-b",
                "--type=json",
                "-p",
                json.dumps(
                    [
                        {"op": "replace", "path": "/spec/selector", "value": selector},
                    ]
                ),
            )

        move({"app": "backstage-source-" + mode})
        try:
            yield
        finally:
            move(original)

    def verify_refusals(self, retained):
        failure = "Catalog publication refresh failed"
        refused = "Catalog publication refused"
        projection = {"stage": "projection", "code": "refresh_failed"}
        faults = (
            ("malformed", failure, projection),
            ("unavailable", refused, {"httpStatus": 503}),
            ("redirect", refused, {"httpStatus": 302}),
            ("oversized", failure, {"stage": "request", "code": "response_too_large"}),
            ("duplicate", failure, projection),
            ("missing-registry", failure, projection),
            ("invalid-registry", failure, projection),
            ("invalid-resource", failure, projection),
            ("entry-limit", failure, projection),
        )
        for mode, message, facts in faults:
            started = now()
            with self.source(mode):
                self.wait_source(mode, lambda stats: stats["reads"] >= 1)
                wait(mode, partial(self.saw, message, since=started, **facts))
                assert self.rows() == retained
                self.wait_source(mode, lambda stats: stats["reads"] >= 1)
            self.assertions.append(mode + "-keeps-last-successful-set")
            wait(
                "refresh after " + mode,
                partial(
                    self.saw,
                    "Catalog publication submitted",
                    since=now(),
                    count=len(retained),
                ),
            )

    def verify_cancellation_and_timeout(self, retained):
        failure = "Catalog publication refresh failed"
        with self.source("stalled"):
            self.wait_source("stalled", lambda stats: stats["reads"] > stats["closed"])
            cancelled = now()
            status, _ = self.backstage_request(
                TASK_ENDPOINT + "/open-agentic-catalog%3Apublication/cancel",
                method="POST",
            )
            assert status == 200, status
            early = self.wait_source("stalled", lambda stats: stats["closed"] == 1)
            assert early["lastClosedMs"] < (REFRESH_TIMEOUT_SECONDS - 2) * 1_000, early
            wait(
                "explicit cancellation",
                lambda: self.saw(
                    failure, since=cancelled, stage="request", code="cancelled"
                ),
            )
            assert self.rows() == retained
            self.assertions.append(
                "scheduler-cancellation-closes-connection-and-retains-set"
            )

            next_run = now()
            expired = self.wait_source("stalled", lambda stats: stats["closed"] >= 2)
            assert (
                (REFRESH_TIMEOUT_SECONDS - 2) * 1_000
                <= expired["lastClosedMs"]
                <= (REFRESH_TIMEOUT_SECONDS + 4) * 1_000
            ), expired
            # The scheduler and SDK have the same configured deadline.
            wait(
                "scheduled deadline",
                lambda: any(
                    self.saw(failure, since=next_run, stage="request", code=code)
                    for code in ("deadline_exceeded", "cancelled")
                ),
            )
            assert self.rows() == retained
            self.assertions.append(
                "scheduled-deadline-closes-connection-and-retains-set"
            )
            self.report["stalledConnectionMs"] = {
                "explicitCancellation": early["lastClosedMs"],
                "deadline": expired["lastClosedMs"],
            }
        restored = now()
        wait(
            "refresh after stalled source",
            lambda: self.saw(
                "Catalog publication submitted", since=restored, count=len(retained)
            ),
        )

    def run(self):
        catalog = ClusterPeer(self.config, "b")
        baseline = catalog.seed("b")
        identifiers = {item["resource"]["canonicalIdentifier"] for item in baseline}
        manifest, _ = self.client.request("GET", "/.well-known/ard.json")
        published = {
            entry["identifier"]: entry
            for entry in manifest["entries"]
            if entry["metadata"]["catalogReleaseId"] != "registry:self"
        }
        assert set(published) == identifiers
        without_ca = self.deploy()
        self.native_items(authorize=False)
        self.assert_scheduler(True)
        wait(
            "provider refuses the untrusted source",
            lambda: self.saw(
                "Catalog publication refresh failed",
                stage="request",
                code="request_failed",
            ),
        )
        assert self.rows() == {}
        self.kube(
            "set",
            "env",
            "deployment/oac-backstage",
            "NODE_EXTRA_CA_CERTS=/config/ca.pem",
        )
        first_uid = self.ready()
        assert first_uid != without_ca
        initial = self.expect_members(identifiers)
        independent = wait("independent Component", self.independent_component)
        for identifier, item in initial.items():
            self.assert_metadata(item, published[identifier])
        self.assertions.append("anonymous-live-helm-membership-trust-and-native-auth")
        self.assertions.append(
            "provider-refuses-untrusted-tls-and-recovers-with-private-ca"
        )
        self.report["browser"] = self.browser(
            list(published.values()), ["private-control", "draft-control"]
        )
        self.assertions.append("stock-browser-titles-owner-description")

        capture = Path(self.config["pluginManifest"]).read_bytes()
        (plugin,) = [
            entry
            for entry in json.loads(capture)["entries"]
            if entry["type"] == "application/agent-plugins+zip"
        ]
        assert plugin["url"].startswith("https://127.0.0.1:") and "data" not in plugin
        self.create_sources(capture.decode("utf-8"))

        agent, unchanged, removed = baseline
        agent_id = agent["resource"]["canonicalIdentifier"]
        representation = copy.deepcopy(agent["representation"])
        representation["data"]["version"] = "2.0.0"
        agent["version"], _ = mutate(
            catalog.author,
            "/api/v1/resources/" + agent["resource"]["id"] + "/versions",
            {"version": "2.0.0", "representations": [representation]},
            201,
        )
        agent["name"] += "-v2 **literal** <em>text</em> https://metadata.invalid/"
        catalog.publish_item(agent)
        added = catalog.create_item("new-component")
        replacement = [agent, unchanged, added]
        expected = {item["resource"]["canonicalIdentifier"] for item in replacement}
        candidate, _ = mutate(
            catalog.publisher_client,
            "/api/v1/publication/snapshots",
            {"host": catalog.host},
            201,
        )
        assert (
            self.client.request("GET", "/.well-known/ard.json")[0] == manifest
            and self.rows() == initial
        )
        self.assertions.append("inactive-candidate-and-private-release-stay-hidden")
        # Retirement can withdraw the previous manifest. Publish the entire
        # replacement in one activation so Backstage observes one new full set.
        retire(catalog, removed)
        candidate, _ = mutate(
            catalog.publisher_client,
            "/api/v1/publication/snapshots",
            {"host": catalog.host},
            201,
        )
        mutate(
            catalog.publisher_client,
            "/api/v1/publication/snapshots/" + candidate["id"] + ":activate",
            {"host": catalog.host, "reason": "Owned Backstage replacement"},
            etag=candidate["etag"],
        )
        changed = self.expect_members(expected)
        assert (
            changed[agent_id]["metadata"]["name"]
            == initial[agent_id]["metadata"]["name"]
        )
        assert (
            changed[agent_id]["metadata"]["uid"] == initial[agent_id]["metadata"]["uid"]
        )
        assert (
            changed[agent_id]["metadata"]["annotations"][ANNOTATION + "version"]
            == "2.0.0"
        )
        unchanged_id = unchanged["resource"]["canonicalIdentifier"]
        assert changed[unchanged_id] == initial[unchanged_id]
        assert self.independent_component() == independent
        self.assertions.append(
            "complete-replacement-updates-adds-removes-at-stable-identity"
        )
        replacement_manifest, _ = self.client.request("GET", "/.well-known/ard.json")
        replacement_entries = {
            entry["identifier"]: entry
            for entry in replacement_manifest["entries"]
            if entry["identifier"] in expected
        }
        assert set(replacement_entries) == expected
        for identifier, item in changed.items():
            self.assert_metadata(item, replacement_entries[identifier])
        self.report["browserReplacement"] = self.browser(
            [
                replacement_entries[key]
                for key in [
                    agent_id,
                    unchanged_id,
                    added["resource"]["canonicalIdentifier"],
                ]
            ],
            [
                published[agent_id]["displayName"],
                published[removed["resource"]["canonicalIdentifier"]]["displayName"],
            ],
        )
        self.assertions.append("stock-browser-replacement-and-literal-markdown")

        contested = catalog.create_item("foreign-claim")
        catalog.snapshot(catalog.publisher_client, catalog.host)
        wait("foreign claim refusal", lambda: self.saw("Catalog publication conflict"))
        assert self.rows() == changed
        self.assertions.append("visible-keyless-collision-refused")
        retire(catalog, contested)
        catalog.snapshot(catalog.publisher_client, catalog.host)
        self.verify_refusals(changed)
        self.verify_cancellation_and_timeout(changed)
        mutate(
            catalog.publisher_client,
            "/api/v1/publication:unpublish",
            {"host": catalog.host, "reason": "Owned Backstage withdrawal"},
        )
        self.client.request("GET", "/.well-known/ard.json", expected=(404,))
        wait(
            "withdrawal",
            lambda: self.saw("Catalog publication refused", httpStatus=404),
        )
        assert self.rows() == changed
        pvc = self.kube(
            "get", "pvc", "backstage-state", "-o", "jsonpath={.metadata.uid}"
        )
        self.kube("rollout", "restart", "deployment/oac-backstage")
        assert self.ready() != first_uid
        wait(
            "withdrawal after restart",
            lambda: self.saw("Catalog publication refused", httpStatus=404),
        )
        assert (
            self.kube("get", "pvc", "backstage-state", "-o", "jsonpath={.metadata.uid}")
            == pvc
        )
        assert self.expect_members(expected) == changed
        self.assertions.append("withdrawn-source-retained-on-same-volume-after-restart")

        catalog.snapshot(catalog.publisher_client, catalog.host)
        wait(
            "successful recovery",
            lambda: self.saw("Catalog publication submitted", count=3),
        )
        for item in replacement:
            retire(catalog, item)
        catalog.snapshot(catalog.publisher_client, catalog.host)
        empty, _ = self.client.request("GET", "/.well-known/ard.json")
        assert [
            entry["metadata"]["catalogReleaseId"] for entry in empty["entries"]
        ] == ["registry:self"]
        self.expect_members(set())
        self.assertions.append("registry-only-clears-own-entities")

        with self.source("entry-url"):
            self.expect_members({ENTRY_PROBE_ID})
            self.wait_source("entry-url", lambda stats: stats["reads"] >= 1)
            self.assertions.append(
                "entry-reference-is-imported-without-following-its-url"
            )

        with self.source("plugin"):
            row = self.expect_members({plugin["identifier"]})[plugin["identifier"]]
            self.assert_metadata(row, plugin)
            assert "plugin.zip" not in json.dumps(
                row
            ) and "packageDigest" not in json.dumps(row)
            stats = self.wait_source("plugin", lambda value: value["reads"] >= 1)
            self.report["pluginManifestSha256"] = hashlib.sha256(capture).hexdigest()
            self.report["pluginManifestRequests"] = {
                key: stats[key] for key in ("reads", "rejected")
            }
            self.assertions.append("genuine-published-plugin-replay")
            self.report["browserPlugin"] = self.browser([plugin], [])
            before = self.ready()
            self.apply(self.settings(False, orphan_strategy="keep"))
            self.kube("rollout", "restart", "deployment/oac-backstage")
            assert self.ready() != before
            self.assert_scheduler(False)
            assert self.rows() == {plugin["identifier"]: row}
            self.assertions.append(
                "keep-policy-retains-provider-entries-across-removal"
            )

            before = self.ready()
            self.apply(self.settings(False))
            self.kube("rollout", "restart", "deployment/oac-backstage")
            assert self.ready() != before
            self.assert_scheduler(False)
            self.expect_members(set())
            assert (
                wait("retained independent Component", self.independent_component)
                == independent
            )
            self.assertions.append(
                "default-provider-removal-preserves-unrelated-component"
            )
        return self.report


if __name__ == "__main__":
    campaign = Campaign(json.load(sys.stdin))
    try:
        print(json.dumps(campaign.run()), flush=True)
    except Exception:
        for args in (
            ("get", "pods", "-o", "wide"),
            ("logs", "deployment/oac-backstage", "--tail=60"),
        ):
            try:
                print(
                    campaign.kube(*args).replace(campaign.token, "[redacted]"),
                    file=sys.stderr,
                )
            except RuntimeError as error:
                print(error, file=sys.stderr)
        raise
