"""Check a selected Directory deployment over verified HTTPS."""

import hashlib
import json
import os
from pathlib import Path
import re
import signal
import ssl
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request

from agntcy_contract import document_digest
from agntcy_fresh import FreshLab, loopback
from agntcy_lab import LIMIT, environment, file_digest
from agntcy_runner import CHECKER, interrupted, native_artifact
from common import run
from peer_wire import NoRedirect
from runner import OUTPUT

LIST = "/v1/agents?pageSize=1"
MANIFESTS = ("/.well-known/ard.json", "/.well-known/ai-catalog.json")


def https_origin(value):
    if not value:
        raise ValueError("AGNTCY_ORIGIN is required; see test/interoperability/agntcy/README.md")
    invalid = "AGNTCY_ORIGIN must be an HTTPS origin without credentials, path, query or fragment"
    if any(character.isspace() or not character.isprintable() or character in "\\?#%" for character in value):
        raise ValueError(invalid)
    parsed = urllib.parse.urlsplit(value)
    if (parsed.scheme != "https" or not parsed.hostname or parsed.username is not None
            or parsed.path not in ("", "/") or parsed.port == 0):
        raise ValueError(invalid)
    host = f"[{parsed.hostname}]" if ":" in parsed.hostname else parsed.hostname
    authority = f"{host}:{parsed.port}" if parsed.port is not None else host
    if parsed.netloc.lower() != authority:
        raise ValueError(invalid)
    return "https://" + authority


class DirectoryHTTP:
    """Issue only GETs to the selected origin, with no redirects or ambient proxy."""

    def __init__(self, origin, ca_file):
        self.origin = origin
        context = ssl.create_default_context(cafile=ca_file)
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect(),
                                                 urllib.request.HTTPSHandler(context=context))

    def get(self, path, *, allow_missing=False):
        request = urllib.request.Request(self.origin + path, headers={"Accept": "application/json"}, method="GET")
        try:
            response = self.opener.open(request, timeout=5)
        except urllib.error.HTTPError as error:
            with error:
                if error.code == 404 and allow_missing:
                    return None
                raise ValueError(f"Directory GET {path} returned HTTP {error.code}") from None
        with response:
            if response.status != 200:
                raise ValueError(f"Directory GET {path} returned HTTP {response.status}")
            media_type = response.headers.get_content_type()
            if media_type != "application/json" and not (media_type.startswith("application/") and media_type.endswith("+json")):
                raise ValueError(f"Directory GET {path} did not return JSON")
            raw = response.read(LIMIT + 1)
        if len(raw) > LIMIT:
            raise ValueError(f"Directory GET {path} exceeded the response size bound")
        return raw


def unique_object(pairs):
    document = {}
    for key, value in pairs:
        if key in document:
            raise ValueError("duplicate member in Directory JSON response")
        document[key] = value
    return document


def invalid_number(_value):
    raise ValueError("invalid number in Directory JSON response")


def document(raw):
    value = json.loads(raw.decode("utf-8"), object_pairs_hook=unique_object, parse_constant=invalid_number)
    if not isinstance(value, dict):
        raise ValueError("expected a Directory JSON object")
    return value


def native_page(http):
    page = document(http.get(LIST))
    rows, total, token = page.get("results"), page.get("totalCount"), page.get("nextPageToken")
    if (not isinstance(rows, list) or type(total) is not int or total < 0 or len(rows) != min(1, total)
            or not isinstance(token, str) or bool(token) != (total > 1)):
        raise ValueError("invalid one-item native Directory List response")
    if any(not isinstance(row, dict) or not all(isinstance(row.get(key), str) and row[key].strip()
                                                for key in ("identifier", "type")) for row in rows):
        raise ValueError("native Directory List entry lacks an identifier or type")
    return dict(path=LIST, page_entries=len(rows), total_count=total, has_continuation=bool(token))


def publication(http, private, evidence):
    for path in MANIFESTS:
        raw = http.get(path, allow_missing=True)
        if raw is not None:
            break
    else:
        raise ValueError("Directory has no manifest at either supported well-known path")
    evidence.update(path=path, bytes=len(raw), sha256=hashlib.sha256(raw).hexdigest())
    entries = document(raw).get("entries")
    if not isinstance(entries, list):
        raise ValueError("Directory manifest must contain an entries array")
    evidence["entries"] = len(entries)
    manifest = private / "manifest.json"
    manifest.write_bytes(raw)
    result = run([sys.executable, "-B", str(CHECKER), "manifest", str(manifest)], env=environment(private),
                 timeout=60, limit=1024 * 1024, check=False)
    if result.code:
        raise ValueError("Directory manifest failed the pinned local ARD checker")


def artifact_round_trip(http, private, ca_file, grpc, evidence):
    lab = FreshLab(dict(certificate=ca_file, private=private, grpc=grpc))
    if not lab.cli.is_file() or file_digest(lab.cli) != lab.lock["cli_sha256"]:
        raise ValueError("install the pinned dirctl with make agntcy-tools-install")
    if lab.native("version").stdout.strip() != lab.lock["cli_version"]:
        raise ValueError("installed dirctl version differs from its pin")
    cid = lab.lock["cid"]
    evidence.update(cid=cid, cli_version=lab.lock["cli_version"])
    try:
        card, reused = native_artifact(lab)
    except (AssertionError, OSError, RuntimeError, ValueError) as error:
        raise ValueError("native fixture push, pull or A2A export failed") from error
    path = f"/v1/agents/{cid}/export?format=a2a"
    exported_digest = document_digest(document(http.get(path)))
    if exported_digest != document_digest(card):
        raise ValueError("Directory HTTPS export differs from the native fixture")
    evidence.update(export_path=path, export_sha256=exported_digest, existing_seed=reused)


def check(origin, ca_file, disposable_grpc):
    OUTPUT.mkdir(parents=True, exist_ok=True)
    directory = Path(tempfile.mkdtemp(prefix="agntcy-existing-", dir=OUTPUT))
    path = directory / "result.json"
    report = dict(status="fail", stage="setup", native_list={}, manifest={},
                  artifact={"status": "unrun" if disposable_grpc else "not-requested"})
    try:
        origin = https_origin(origin)
        if not ca_file:
            raise ValueError("AGNTCY_CA_FILE is required for verified HTTPS")
        if disposable_grpc:
            loopback(origin, "https")
            if not re.fullmatch(r"127\.0\.0\.1:[0-9]{1,5}", disposable_grpc):
                raise ValueError("AGNTCY_DISPOSABLE_GRPC must be a loopback port forward")
            loopback("http://" + disposable_grpc, "http")
        report["origin"] = origin
        with tempfile.TemporaryDirectory(dir=directory, prefix="private-") as temporary:
            private = Path(temporary)
            http = DirectoryHTTP(origin, ca_file)
            report["stage"] = "native-list"
            report["native_list"] = native_page(http)
            report["stage"] = "manifest"
            publication(http, private, report["manifest"])
            if disposable_grpc:
                report["stage"] = "artifact"
                report["artifact"]["status"] = "fail"
                artifact_round_trip(http, private, ca_file, disposable_grpc, report["artifact"])
                report["artifact"]["status"] = "pass"
        report.update(status="pass", stage="complete")
    except (KeyboardInterrupt, OSError, RuntimeError, ValueError) as error:
        report["error"] = str(error)[:512]
        print("AGNTCY Directory check failed: " + report["error"], file=sys.stderr, flush=True)
    finally:
        path.write_text(json.dumps(report, indent=2) + "\n")
        print("AGNTCY Directory report: " + str(path), flush=True)
    return 0 if report["status"] == "pass" else 1


def main():
    if not __debug__:
        print("AGNTCY qualification requires Python assertions", file=sys.stderr)
        return 2
    for signum in (signal.SIGINT, signal.SIGTERM, signal.SIGALRM):
        signal.signal(signum, interrupted)
    signal.setitimer(signal.ITIMER_REAL, 240)
    try:
        return check(os.getenv("AGNTCY_ORIGIN"), os.getenv("AGNTCY_CA_FILE"), os.getenv("AGNTCY_DISPOSABLE_GRPC"))
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)


if __name__ == "__main__":
    sys.exit(main())
