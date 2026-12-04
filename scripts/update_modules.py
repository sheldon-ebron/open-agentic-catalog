"""Update Go module files and Cargo locks with their pinned command-line tools."""

from datetime import datetime, timedelta
from email.utils import parsedate_to_datetime
from functools import lru_cache
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tomllib
from urllib.error import HTTPError
from urllib.parse import quote, urlencode
from urllib.request import Request, urlopen

from go_module_source import stage
from update_common import Held


def run(argv, cwd, env):
    return subprocess.check_output(argv, cwd=cwd, env=env, text=True, timeout=180)


def json_rows(raw):
    decoder = json.JSONDecoder()
    raw = raw.strip()
    while raw:
        row, end = decoder.raw_decode(raw)
        yield row
        raw = raw[end:].lstrip()


def stable(version):
    match = re.fullmatch(r"v?(\d+)\.(\d+)\.(\d+)(?:\+[\w.-]+)?", version)
    return tuple(map(int, match.groups())) if match else ()


def find_go_publication(name, version, since, pages):
    for _ in range(pages):
        query = urlencode({"since": since.isoformat(), "limit": 2000})
        with urlopen("https://index.golang.org/index?" + query, timeout=15) as response:
            page = [json.loads(line) for line in response]
        for row in page:
            if row["Path"] == name and row["Version"] == version:
                return datetime.fromisoformat(row["Timestamp"])
        if len(page) < 2000:
            break
        since = datetime.fromisoformat(page[-1]["Timestamp"])
    return None


def go_publication(name, version, commit_time):
    # The .info timestamp dates the commit. A release may be tagged much later.
    second = timedelta(seconds=1)
    found = find_go_publication(name, version, datetime.fromisoformat(commit_time) - second, 2)
    if found:
        return found

    # Use the proxy's cache date only to locate another index page. Admission
    # still requires the timestamp on the exact module/version index record.
    path = re.sub(r"[A-Z]", lambda m: "!" + m[0].lower(), f"{name}/@v/{version}.mod")
    request = Request("https://proxy.golang.org/" + quote(path, safe="/!@"), method="HEAD")
    try:
        with urlopen(request, timeout=15) as response:
            hint = response.headers.get("Last-Modified")
    except HTTPError as error:
        if error.code not in (404, 405, 410, 501):
            raise
        hint = None
    if hint:
        try:
            cached = parsedate_to_datetime(hint)
        except ValueError:
            cached = None
        if cached and cached.tzinfo:
            found = find_go_publication(name, version, cached - second, 1)
            if found:
                return found
    raise Held(f"{name}@{version}: publication date absent from the bounded public index lookup")


def go_environment():
    env = {k: v for k, v in os.environ.items() if not k.startswith("GO")}
    return dict(env, GOWORK="off", GOENV="off", GOTOOLCHAIN="local",
                GOPROXY="https://proxy.golang.org", GOSUMDB="sum.golang.org")


def pinned_go(root, env):
    version = "go" + re.search(r"^go (\S+)$", (root / "go.mod").read_text(), re.M)[1]
    launcher = os.environ.get("GO", "go")
    # Locate an installed toolchain without an implicit compiler download.
    bootstrap = dict(env, GOTOOLCHAIN=version, GOPROXY="off")
    goroot = run([launcher, "env", "GOROOT"], root, bootstrap)
    go = Path(goroot.strip()) / "bin/go"
    if run([go, "version"], root, env).split()[2] != version:
        raise ValueError(f"put the pinned {version} executable on PATH or set GO to its path")
    return go


def update_go(root, project, work, cutoff):
    directory = root / project
    modfile = (work / project / "go.mod").resolve()
    env = go_environment()
    # Go's telemetry mode is stored in user configuration. Keep this command
    # local even on an opted-in host and leave the maintainer's settings intact.
    env.setdefault("GOPATH", str(Path.home() / "go"))
    env.update(HOME=str(work), XDG_CONFIG_HOME=str(work / ".config"))
    go = pinned_go(root, env)
    run([go, "telemetry", "off"], directory, env)

    def command(*args):
        return run([go, *args], directory, env)

    alt = "-modfile=" + str(modfile)

    def build_list():
        rows = json_rows(command("list", alt, "-mod=readonly", "-m", "-json", "all"))
        return {r["Path"]: r.get("Replace", r) for r in rows if not r.get("Main")}

    @lru_cache(maxsize=None)
    def admitted(name, version):
        target = name + "@" + version
        row = json.loads(command("list", alt, "-mod=readonly", "-m", "-retracted", "-json", target))
        if row.get("Retracted") or datetime.fromisoformat(row["Time"]) > cutoff:
            return False
        return go_publication(name, version, row["Time"]) <= cutoff

    before = build_list()
    manifest = json.loads(command("mod", "edit", alt, "-json"))
    candidates = []
    for requirement in manifest.get("Require") or []:
        name = requirement["Path"]
        selected = before[name]
        old = stable(selected.get("Version", ""))
        if selected["Path"] != name:
            continue
        if not old:
            print(f"manual {name}@{selected['Version']}: select the next upstream revision explicitly", flush=True)
            continue
        row = json.loads(command("list", alt, "-mod=readonly", "-m", "-versions", "-json", name))
        for version in reversed(row.get("Versions", [])):
            candidate = stable(version)
            if candidate and candidate[0] == old[0] and candidate > old and admitted(name, version):
                candidates.append(name + "@" + version)
                break
    if not candidates:
        return
    if project == Path("."):
        # Tidy traverses the main module, including any ignored build outputs
        # under it. Use the same source selection as make module-check.
        directory = work / ".go-source"
        stage(root, directory)
    command("get", alt, *candidates)
    command("mod", "tidy", alt)
    after = build_list()
    updated_manifest = json.loads(command("mod", "edit", alt, "-json"))
    if any(manifest.get(k) != updated_manifest.get(k) for k in ("Go", "Toolchain", "Replace")):
        raise Held("Go update requires a change to the compiler or replacements")
    for name, row in after.items():
        old = before.get(name, {})
        version = row.get("Version")
        if (row["Path"], version) == (old.get("Path"), old.get("Version")):
            continue
        if not version or not admitted(row["Path"], version):
            raise Held(f"{name}@{version}: selected Go dependency is retracted or falls inside the cutoff")
        if stable(version) and stable(version) < stable(old.get("Version", "")):
            raise Held(f"{name}: Go selected a downgrade to {version}")


def crate_index(name):
    if not re.fullmatch(r"[a-zA-Z0-9_-]+", name):
        raise ValueError(f"invalid crate name: {name}")
    path = name.lower()
    prefix = str(len(path)) if len(path) < 3 else ("3/" + path[0] if len(path) == 3 else path[:2] + "/" + path[2:4])
    with urlopen(f"https://index.crates.io/{prefix}/{path}", timeout=15) as response:
        return {r["vers"]: r for r in map(json.loads, response) if r["name"] == name}


def locked_crates(lock):
    entries = {}
    for row in tomllib.loads(lock.read_text())["package"]:
        if "source" in row:
            if row["source"] != "registry+https://github.com/rust-lang/crates.io-index":
                raise Held(f"{row['name']}: review the non-crates.io source manually")
            entries[row["name"], row["version"]] = row["checksum"]
    return entries


def cargo_lock(directory, cargo, env, cutoff, records):
    lock = directory / "Cargo.lock"
    initial = locked_crates(lock)
    command = [cargo, "update"]
    run(command, directory, env)
    retried = set()
    while True:
        latest = None
        after = locked_crates(lock)
        for (name, version), checksum in sorted(after.items()):
            old = initial.get((name, version))
            if old == checksum:
                continue
            rows = records(name)
            row = rows.get(version, {})
            if old or row.get("cksum") != checksum:
                raise ValueError(f"{name}@{version}: Cargo lock and registry checksum disagree")
            if not row.get("pubtime") or type(row.get("yanked")) is not bool:
                raise Held(f"{name}@{version}: missing crate publication time or yank status")
            date = datetime.fromisoformat(row["pubtime"])
            key = stable(version)
            if key and not row["yanked"] and date <= cutoff:
                latest = max(date, latest or date)
                continue
            # Ask Cargo to solve with an older release on the same compatibility line.
            # Existing reviewed bytes may be retained even inside the cutoff.
            options = []
            for v, r in rows.items():
                k = stable(v)
                if (not key or not k or k >= key or k[0] != key[0]
                    or (key[0] == 0 and (k[1] != key[1] or key[1] == 0)) or r.get("yanked") is not False):
                    continue
                if initial.get((name, v)) == r.get("cksum") or (r.get("pubtime") and datetime.fromisoformat(r["pubtime"]) <= cutoff):
                    options.append((k, v))
            if not options or (name, version) in retried:
                raise Held(f"{name}@{version}: no eligible Cargo selection; keep the prior lock")
            retried.add((name, version))
            attempt = subprocess.run([*command, "-p", name + "@" + version, "--precise", max(options)[1]],
                                     cwd=directory, env=env, text=True, stderr=subprocess.PIPE, timeout=180)
            if attempt.returncode and "failed to select a version" in attempt.stderr:
                raise Held(f"{name}@{version}: dependency constraints exclude the older selection")
            if attempt.returncode:
                raise RuntimeError(attempt.stderr.strip())
            break
        else:
            for name, version in initial.keys() - after.keys():
                replacements = [v for n, v in after.keys() - initial.keys() if n == name]
                if replacements and stable(version) and all(stable(v) < stable(version) for v in replacements):
                    raise Held(f"{name}: Cargo selected a downgrade from {version}")
            return latest


def update_rust(root, project, work, cutoff):
    tools = root / "test/sdk/.tools/rust"
    settings = work / "test/sdk/rust/tools.json"
    config = json.loads(settings.read_text())
    binary = tools / "rustup/toolchains" / (config["rust"] + "-" + config["host"]) / "bin"
    cargo = binary / "cargo"
    env = {k: v for k, v in os.environ.items() if not k.startswith(("CARGO", "RUST"))}
    env.update(CARGO_HOME=str(tools / "cargo"), RUSTC=str(binary / "rustc"), CARGO_NET_RETRY="1")
    if run([cargo, "--version"], work, env).split()[1] != config["rust"]:
        raise ValueError(f"require Cargo {config['rust']}")
    directory = work / project
    records = lru_cache(maxsize=None)(crate_index)
    dates = []
    if project == Path("test/sdk/rust"):
        for stem, cache in (("generator", "generator"), ("deny", "deny-source")):
            archive = tools / "downloads" / (cache + ".tar.gz")
            if not archive.is_file():
                raise Held(f"{stem}: prepare its pinned upstream source archive for a tool-lock update")
            with archive.open("rb") as source:
                if hashlib.file_digest(source, "sha256").hexdigest() != config[stem]["archiveSha256"]:
                    raise ValueError(f"{stem}: pinned upstream archive checksum mismatch")
                source.seek(0)
                tree = directory / cache
                with tarfile.open(fileobj=source) as bundle:
                    bundle.extractall(tree, filter="data")
            source_dir, = tree.iterdir()
            output = directory / (stem + ".lock")
            shutil.copyfile(output, source_dir / "Cargo.lock")
            dates.append(cargo_lock(source_dir, cargo, env, cutoff, records))
            shutil.copyfile(source_dir / "Cargo.lock", output)
    else:
        for location in {project, Path("sdk/rust")}:
            src = work / location / "src"
            if (root / location / "src").is_dir() and not src.exists():
                src.symlink_to(root / location / "src", target_is_directory=True)
        dates.append(cargo_lock(directory, cargo, env, cutoff, records))
    latest = max((d for d in dates if d is not None), default=None)
    if latest and latest > datetime.fromisoformat(config["dependencyCutoff"]):
        # The existing installer compares UTC timestamp strings through second precision.
        config["dependencyCutoff"] = cutoff.isoformat(timespec="seconds").replace("+00:00", "Z")
        settings.write_text(json.dumps(config, indent=2) + "\n")
