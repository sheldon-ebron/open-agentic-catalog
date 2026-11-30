#!/usr/bin/env python3
"""Upgrade an owned Compose Catalog from the admitted v0.1.2 image in place."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import subprocess
import sys
import tempfile
import uuid

from federation import Client, set_fixture
from http_client import fixture_tls_context
from postgres_archive import dump_archive, temporary_archive
import release_upgrade_data as data
from runner import command, compose_environment, write_document

ROOT = Path(__file__).resolve().parents[2]
TAG = "v0.1.2"


def expected_ledger(phase):
    if phase == "released":
        paths = subprocess.check_output(["git", "ls-tree", "--name-only", "refs/tags/" + TAG + ":migrations"], text=True).splitlines()
    else:
        paths = [p.name for p in (ROOT / "migrations").glob("*.sql")]
    rows = []
    for name in sorted(paths):
        if not name.endswith(".sql"):
            continue
        version = int(name.split("_", 1)[0])
        content = (subprocess.check_output(["git", "show", "refs/tags/" + TAG + ":migrations/" + name]) if phase == "released"
                   else (ROOT / "migrations" / name).read_bytes())
        rows.append({"version": version, "name": name, "checksum": hashlib.sha256(content).hexdigest(), "applied": True})
    assert [r["version"] for r in rows] == list(range(1, len(rows) + 1)), "gap in expected core ledger"
    return rows


def check_apply(result, expected):
    assert result["applied"] == expected, "owner applied an unexpected migration set"
    privileges = result["runtimePrivileges"]
    assert len(privileges) == 2 and {p["runtimeRole"] for p in privileges} == {"api", "worker"}
    for role in privileges:
        assert role["compliant"] is True and role["databaseRole"] == "catalog_" + role["runtimeRole"]
        assert not role.get("differences") and role["manifestVersion"] > 0 and role["schema"] == "public"
    return {"applied": [row["version"] for row in expected], "runtimePrivileges": privileges}


class Upgrade:
    def __init__(self, artifacts, output, temp):
        self.inputs = artifacts
        self.artifacts = json.loads(artifacts.read_bytes())
        self.output, self.temp = output, temp
        self.suffix = secrets.token_hex(6)
        self.project = "catalog-upgrade-" + self.suffix
        self.fixture = temp / "fixture"
        self.fixture.mkdir()
        base = {k: v for k, v in os.environ.items() if not k.startswith(("CATALOG_", "COMPOSE_"))}
        base["CATALOG_FUNCTIONAL_COMMIT"] = self.artifacts["candidate"]["commit"]
        self.env = compose_environment(base, self.suffix, self.fixture)
        self.base = "http://127.0.0.1:" + self.env["CATALOG_COMPOSE_HTTP_PORT"]
        self.api = Client(self.base, "local-admin")
        self.overlay = temp / "upgrade.compose.json"
        self.compose_cmd = ["docker", "compose", "--env-file", "/dev/null", "--project-name", self.project,
                            "-f", "compose.yaml", "-f", "test/functional/compose.yaml", "-f", str(self.overlay)]
        self.report = {"project": self.project, "status": "failed", "phase": "prepare", "cleanup": "pending"}
        self.started = False

    def run(self, args, *, seconds=90, capture=True, limit=8 << 20):
        return command(args, self.env, seconds, capture=capture, limit=limit)

    def compose(self, *args, **kwargs):
        return self.run(self.compose_cmd + list(args), **kwargs)

    def sql(self, statement, **values):
        flags = [flag for name, value in values.items() for flag in ("-v", name + "=" + value)]
        # psql expands :'name' as a quoted SQL literal only on its standard input.
        value = subprocess.run([*self.compose_cmd, "exec", "-T", "postgres", "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
                                "-U", "catalog", "-d", "catalog", *flags], env=self.env, input=statement.encode(),
                               stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=15, check=True)
        return value.stdout.decode().strip()

    def prepare(self):
        fixture_bin = self.fixture / "federation-fixture"
        command(["go", "build", "-mod=readonly", "-trimpath", "-o", str(fixture_bin), "./test/functional/fixture"],
                dict(self.env, CGO_ENABLED="0"), 180)
        fixture_bin.chmod(0o555)  # Read/execute by the non-root fixture container.
        self.run([str(fixture_bin), "generate", "--directory", str(self.fixture), "--subnet", self.env["CATALOG_COMPOSE_SUBNET"]])
        # Each running server is checked against its own admitted OpenAPI
        # bytes. Only the test validator is built with the released embed.
        spec = "api/openapi/control-v1.yaml"
        old = self.temp / "released-openapi.yaml"
        old.write_bytes(self.run(["git", "show", self.artifacts["released"]["commit"] + ":" + spec]))
        overlay = self.temp / "released-openapi-overlay.json"
        overlay.write_text(json.dumps({"Replace": {str(ROOT / spec): str(old)}}))
        for phase, path, flags in (("released", old, ["-overlay=" + str(overlay)]), ("candidate", ROOT / spec, [])):
            assert hashlib.sha256(path.read_bytes()).hexdigest() == self.artifacts[phase]["openapiSha256"]
            self.run(["go", "build", "-mod=readonly", *flags, "-o", str(self.temp / (phase + "-response-contract")),
                      "./test/functional/contracts"], seconds=180)
        os.environ.pop("CATALOG_FUNCTIONAL_OPERATION_COVERAGE", None)
        self.env.update(CATALOG_PUBLIC_BASE_URL=self.base, CATALOG_WORKER_CONCURRENCY="1", CATALOG_JOBS_MAX_ATTEMPTS="7",
                        CATALOG_WORKER_LEASE_DURATION="2m", CATALOG_FEDERATION_REQUEST_TIMEOUT="5s",
                        CATALOG_FUNCTIONAL_FIXTURE_IMAGE=self.artifacts["released"]["image"])
        config = self.fixture / "released-config.json"
        config.write_bytes(self.run(["git", "show", "refs/tags/" + TAG + ":config/postgres.json"]))
        config.chmod(0o444)  # Public released settings, mounted read-only inside the non-root services.
        self.peer = Client("https://127.0.0.1:" + self.env["CATALOG_COMPOSE_FIXTURE_PORT"],
                           ssl_context=fixture_tls_context(self.fixture / "trust/functional-ca.pem"), catalog=False)
        for kind in ("container", "volume", "network"):
            assert not self.inventory(kind), "selected Compose project already exists"

    def select(self, phase):
        self.phase = phase
        self.current = self.artifacts[phase]
        os.environ["CATALOG_FUNCTIONAL_CONTRACT_DRIVER"] = str(self.temp / (phase + "-response-contract"))
        config = self.fixture / "released-config.json" if phase == "released" else ROOT / "config/postgres.json"
        overlay = {"services": {role: {"volumes": [f"{config}:/config/config.json:ro"]} for role in ("api", "worker", "provision", "migrate")}}
        overlay["services"]["federation-fixture"] = {"entrypoint": ["/fixture/federation-fixture"],
                                                    "command": ["serve", "--directory", "/fixture", "--release-upgrade"]}
        self.overlay.write_text(json.dumps(overlay))
        self.env["IMAGE"] = self.current["image"]
        services = json.loads(self.compose("config", "--format", "json"))["services"]
        for role in ("migrate", "provision", "api", "worker"):
            assert services[role]["image"] == self.current["image"], f"{phase} {role} selected a different image"
        assert services["provision"]["command"][:2] == ["identity", "provision-development"]

    def inventory(self, resource):
        flags = ["--all"] if resource == "container" else []
        return self.run(["docker", resource, "ls", *flags, "--quiet", "--filter", "label=com.docker.compose.project=" + self.project]).strip()

    def step(self, phase):
        self.report["phase"] = phase
        write_document(self.output / "report.json", self.report)
        print("Release upgrade | " + phase, flush=True)

    def cleanup(self):
        if not self.started:
            return
        self.compose("down", "--volumes", "--remove-orphans", "--timeout", "10", capture=False)
        for resource in ("container", "volume", "network"):
            if self.inventory(resource):
                raise ValueError("owned Compose " + resource + " remains")

    def container_image(self, container):
        actual = self.run(["docker", "inspect", "--format", "{{.Image}}", container]).decode().strip()
        assert actual == self.current["imageId"], "unexpected " + self.phase + " container image"
        return actual

    def oneshot(self, service, *args):
        name = self.project + "-" + service + "-" + secrets.token_hex(4)
        try:
            raw = self.compose("run", "--no-deps", "--pull", "never", "-T", "--name", name, service, *args)
            image_id = self.container_image(name)
            operation = args[1] if service == "migrate" else "provision"
            self.report.setdefault(self.phase + "OwnerImages", {})[operation] = image_id
            return json.loads(raw) if service == "migrate" else None
        finally:
            # Compose run leaves stopped one-off containers. Verify ownership before deleting.
            records = self.run(["docker", "ps", "-aq", "--filter", "name=^/" + name + "$", "--filter",
                                "label=com.docker.compose.project=" + self.project]).strip()
            if records:
                self.run(["docker", "rm", "-fv", name])

    def owner(self, action):
        return self.oneshot("migrate", "migrate", action, "--config", "/config/config.json")

    def start_roles(self):
        self.compose("up", "--detach", "--no-deps", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "90", "api", "worker", seconds=110)
        logins = {}
        for role in ("api", "worker"):
            container = self.compose("ps", "-q", role).decode().strip()
            self.container_image(container)
            networks = json.loads(self.run(["docker", "inspect", "--format", "{{json .NetworkSettings.Networks}}", container]))
            address = networks[self.project + "_default"]["IPAddress"]
            login = self.sql("SELECT DISTINCT usename FROM pg_stat_activity WHERE datname=current_database() AND client_addr=:'address'::inet;",
                             address=address)
            assert login == "catalog_" + role, f"{self.phase} {role} has missing or unexpected PostgreSQL sessions"
            logins[role] = login
        worker_port = self.compose("port", "worker", "9090").decode().strip()
        assert re.fullmatch(r"127\.0\.0\.1:[0-9]+", worker_port)
        worker = Client("http://" + worker_port).request("GET", "/status")[0]
        info = self.api.request("GET", "/api/v1/service-information")[0]
        version = self.api.request("GET", "/version")[0]
        for response in (worker, info, version):
            assert all(response[field] == self.current[field] for field in ("version", "commit", "sourceState"))
        assert worker["ready"] and worker["role"] == "worker" and info["role"] == "api"
        raw = self.api.request("GET", "/openapi/control-v1.yaml", decode_body=False)[0]
        assert hashlib.sha256(raw).hexdigest() == self.current["openapiSha256"]
        ids = {"api": str(uuid.UUID(info["instanceId"])), "worker": str(uuid.UUID(worker["instanceId"]))}
        assert ids["api"] != ids["worker"]
        return {"instances": ids, "imageId": self.current["imageId"], "databaseLogins": logins,
                "build": version, "openapiSha256": self.current["openapiSha256"]}

    def clients(self, seed, private):
        args = [sys.executable, "-B", "test/upgrade/readback.py", "--inputs", str(self.inputs), "--phase", self.phase,
                "--base-url", self.base, "--seed", str(seed), "--private-identifier", private["body"]["canonicalIdentifier"],
                "--baseline", str(self.temp / "cli-baseline.json")]
        result = command(args, dict(self.env, CATALOG_REMOTE_TOKEN="local-reader", CATALOG_UPGRADE_PUBLICATION_TOKEN="local-admin"), 60, capture=True)
        return json.loads(result)

    def backup(self):
        with temporary_archive(self.compose, "postgres") as archive:
            dump_archive(self.compose, "postgres", archive)
            toc = self.compose("exec", "-T", "postgres", "pg_restore", "--list", archive).decode()
            for relation in ("jobs", "catalog_schema_migrations"):
                assert " TABLE DATA public " + relation + " " in toc, "missing " + relation + " in archive"
            dump = self.temp / "recovery.dump"
            self.compose("cp", "postgres:" + archive, str(dump))
            with dump.open("rb") as stream:
                return hashlib.file_digest(stream, "sha256").hexdigest()

    def execute(self):
        self.prepare()
        self.select("released")
        self.step("released install and owner checks")
        self.started = True
        self.compose("up", "--detach", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "60", "postgres", "federation-fixture")
        pg_version = self.sql("SHOW server_version_num;")
        assert int(pg_version) // 10000 == 18
        self.report["postgresVersion"] = pg_version
        database_id = self.sql("SELECT system_identifier FROM pg_control_system();")
        assert database_id.isdecimal()
        self.report["postgresSystemIdentifier"] = database_id
        predecessor = expected_ledger("released")
        target = expected_ledger("candidate")
        assert len(predecessor) == 55 and target[:55] == predecessor and len(target) >= 56
        self.report["releasedOwner"] = check_apply(self.owner("apply"), predecessor)
        assert self.owner("plan") == predecessor
        self.oneshot("provision")
        self.report["releasedRuntime"] = self.start_roles()
        self.step("released governance and scoped permissions")
        smoke = json.loads(self.run([self.current["cli"], "smoke", "--base-url", self.base, "--run-id", "upgrade-" + self.suffix], seconds=130))
        assert smoke["status"] == "passed" and smoke["resources"]
        seed = self.temp / "seed.json"
        write_document(seed, smoke)
        resource = self.api.request("GET", data.RESOURCES + "/" + smoke["resources"][0]["resourceId"])[0]
        private = data.private_seed(self.base, resource["namespaceId"], self.suffix)
        self.report[self.phase + "PrivateReads"] = data.private_reads(self.base, private)
        self.report["releasedClients"] = self.clients(seed, private)
        self.step("occupy released worker and enqueue distinct sync")
        sync = data.seed_sync(self.api, self.peer)
        self.step("drain API then worker")
        self.compose("stop", "--timeout", "12", "api")
        assert self.peer.request("GET", "/pressure/state")[0]["active"] == 1, "worker hold lost before API drained"
        self.compose("stop", "--timeout", "12", "worker")
        held = self.peer.request("GET", "/pressure/state")[0]
        assert held["held"] and held["peak"] == 1 and not held["expired"], "worker hold expired"
        self.peer.request("POST", "/pressure/release", expected=(204,))
        assert self.peer.request("GET", "/pressure/state")[0]["expired"] is False
        assert self.sql("SELECT state, attempt FROM jobs WHERE tenant_id=:'tenant' AND id=:'id';", tenant=sync["tenant"], id=sync["job"]) == "queued|0"
        assert self.sql("SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND usename IN ('catalog_api','catalog_worker');") == "0"
        self.report["queued"] = {"id": sync["job"], "attempt": 0, "holdingJob": sync["holdingJob"]}
        self.step("quiescent backup")
        self.report["dumpSha256"] = self.backup()
        self.step("candidate owner plan")
        self.select("candidate")
        pending = target[55:]
        assert self.owner("plan") == predecessor + [dict(row, applied=False) for row in pending]
        self.step("candidate owner apply")
        applied = self.owner("apply")
        self.step("candidate migration and runtime privilege verification")
        self.report["candidateOwner"] = check_apply(applied, pending)
        assert self.owner("plan") == target
        assert self.sql("SELECT system_identifier FROM pg_control_system();") == database_id
        set_fixture(self.peer, "replacement")
        self.step("candidate startup and retained reads")
        self.report["candidateRuntime"] = self.start_roles()
        assert set(self.report["releasedRuntime"]["instances"].values()).isdisjoint(self.report["candidateRuntime"]["instances"].values())
        self.report["candidateClients"] = self.clients(seed, private)
        self.report[self.phase + "PrivateReads"] = data.private_reads(self.base, private)
        self.step("original Job, migrated search and scoped replay")
        self.report["refreshed"] = data.finish_sync(self.api, self.peer, sync, self.sql)
        self.report["replay"] = data.replay(self.base, private, self.sql)
        fresh, _ = data.create(self.api, data.RESOURCES, data.resource_body(resource["namespaceId"], self.suffix + "-new"))
        read = self.api.request("GET", data.RESOURCES + "/" + fresh["id"])[0]
        assert read["id"] == fresh["id"] and read["namespaceId"] == resource["namespaceId"] and read["tenantId"] == data.PRIMARY
        assert read["canonicalIdentifier"] == fresh["canonicalIdentifier"] == data.resource_body(resource["namespaceId"], self.suffix + "-new")["canonicalIdentifier"]
        self.report["retainedResourceId"], self.report["newResourceId"] = private["id"], fresh["id"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--inputs", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args()
    if not __debug__:
        parser.error("the qualification requires enabled Python assertions")
    output = args.output.resolve() / "compose"
    output.mkdir(mode=0o700, parents=True, exist_ok=False)
    temp = Path(tempfile.mkdtemp(dir=output))
    report = {"status": "failed", "phase": "prepare", "cleanup": "pending"}
    drill = None
    def terminate(signum, _frame):
        raise InterruptedError(f"Compose upgrade interrupted by signal {signum}")

    previous = signal.signal(signal.SIGTERM, terminate)
    try:
        drill = Upgrade(args.inputs.resolve(), output, temp)
        report = drill.report
        drill.execute()
        report["phase"] = "cleanup"
    finally:
        # A second termination request must not interrupt the bounded owned cleanup.
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        try:
            try:
                if drill is not None:
                    drill.cleanup()
            finally:
                shutil.rmtree(temp)
            report["cleanup"] = "passed"
            if report["phase"] == "cleanup":
                report.update(status="passed", phase="complete")
        finally:
            signal.signal(signal.SIGTERM, previous)
            if report["cleanup"] != "passed":
                report.update(cleanup="failed", status="failed")
            write_document(output / "report.json", report)
            print("Compose upgrade evidence:", output / "report.json", flush=True)


if __name__ == "__main__":
    main()
