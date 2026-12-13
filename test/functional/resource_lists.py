"""Independent inventory/page oracles; no Catalog code or optional tools."""

from datetime import datetime
import json
from urllib.parse import parse_qs, urlsplit


SEED_TENANT = "00000000-0000-7000-8000-000000000001"

# Go's documented Unicode whitespace boundary; Python's default strip also
# removes U+001C-U+001F, which remain literal opaque-identifier characters.
IDENTIFIER_SPACE = "\t\n\v\f\r \x85\xa0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"


def invalid_identifier_filter(query):
    """Omission is valid. A supplied Resource identifier cannot be blank or contain NUL."""
    identifier = query.get("canonicalIdentifier")
    return identifier is not None and (not identifier.strip(IDENTIFIER_SPACE) or "\x00" in identifier)


def canonical_filter(value):
    """Normalize an accepted query for comparison, without validating via the API."""
    value = value.strip(IDENTIFIER_SPACE)
    parts = value.split(":", 3)
    if len(parts) == 4 and parts[0].lower() == "urn" and parts[1].lower() == "air":
        # Preserve namespace/name spelling. Go uses simple Unicode lowercase.
        domain = parts[2].removesuffix(".").replace("\u0130", "i").lower()
        return "urn:air:" + domain + ":" + parts[3]
    return value


def check_page(name, page, inventory, *, limit=20, kind="", canonical_identifier="", parent=None, offset=0):
    if name == "listResources":
        identifier = canonical_filter(canonical_identifier)
        expected = sorted((item for item in inventory if (not kind or item["kind"] == kind)
                           and (not canonical_identifier or item["canonicalIdentifier"] == identifier)),
                          key=lambda item: (datetime.fromisoformat(item["updatedAt"]), item["id"]), reverse=True)
    else:
        assert name == "listResourceVersions" and parent
        expected = sorted((item for item in inventory if item["resourceId"] == parent), key=lambda item: item["id"])
    wanted = expected[offset:offset + limit]
    def retained(item):
        return {key: datetime.fromisoformat(value) if key in {"createdAt", "updatedAt"} else value for key, value in item.items()}
    assert [retained(item) for item in page["items"]] == [retained(item) for item in wanted], "incorrect list selection/order/continuation"
    assert len({item["id"] for item in page["items"]}) == len(wanted), "duplicate list identity"
    assert bool(page.get("nextCursor")) == (offset + limit < len(expected)), "incorrect list continuation"


def check_seed(item, seed):
    assert (item["id"], item["kind"], item["canonicalIdentifier"]) == (
        seed["resourceId"], seed["kind"], seed["identifier"]), "seed Resource identity mismatch"
    assert item["tenantId"] == SEED_TENANT, "seed Resource tenant mismatch"


def _catalog_selection(inventory, kinds=()):
    return {(seed["resourceId"], seed["listingId"], seed["releaseId"], seed["kind"], seed["identifier"])
            for seed in inventory if not kinds or seed["kind"] in kinds}


def _check_catalog_slice(name, page, expected, limit, offset=0):
    total = len(expected)
    if name == "searchCatalog":
        assert page["durableTotal"] == total, "incorrect catalog total"
        assert page["liveCount"] == 0, "unexpected catalog live count"
    else:
        assert name == "browseCatalog"
        assert page["total"] == total, "incorrect catalog total"
    assert len(page["items"]) == min(limit, total - offset), "incorrect catalog page size"
    assert bool(page.get("nextCursor")) == (offset + limit < total), "incorrect catalog continuation"
    seen = set()
    for item in page["items"]:
        if name == "searchCatalog":
            assert item["type"] == "local", "nonlocal item in seeded catalog search"
            local = item["local"]
            assert (item["kind"], item["identifier"], item["id"]) == (
                local["resource"]["kind"], local["resource"]["canonicalIdentifier"], "local:" + local["release"]["id"]
            ), "incorrect search projection"
        else:
            local = item
        resource = local["resource"]
        assert resource["tenantId"] == SEED_TENANT, "seed Resource tenant mismatch"
        seen.add((resource["id"], local["listing"]["id"], local["release"]["id"], resource["kind"], resource["canonicalIdentifier"]))
    # Rank is independent of seed order. A full-size unique subset is the exact set on an unpaged result.
    assert len(seen) == len(page["items"]) and seen <= expected, "incorrect catalog item identities"
    return seen


def check_catalog_page(name, page, inventory, *, url, body):
    """Generated requests have no issued cursor. Check first pages supported by the seed."""
    if name == "browseCatalog":
        query = parse_qs(urlsplit(url).query, keep_blank_values=True)
        assert not any(query.get("cursor", [])), "unbound generated catalog cursor"
        if query.keys() - {"limit", "kind", "cursor"}:
            return False
        assert all(len(values) == 1 for values in query.values()), "repeated catalog query parameter"
        kinds = query.get("kind", [])
        limit = int(query["limit"][0]) if "limit" in query else 20
    else:
        assert name == "searchCatalog"
        query = json.loads(body)
        assert not query.get("cursor"), "unbound generated catalog cursor"
        if query.keys() - {"limit", "kinds", "origins", "cursor"} or query.get("origins", ["local"]) != ["local"]:
            return False
        kinds = query.get("kinds", [])
        limit = query.get("limit", 20)
    _check_catalog_slice(name, page, _catalog_selection(inventory, kinds), limit)
    return True


def check_catalog_pages(name, pages, inventory):
    """Compare a complete single-item Search/Browse traversal to the independent smoke seed."""
    expected = _catalog_selection(inventory)
    assert expected and len(pages) == len(expected), "incorrect catalog page count"
    seen = set()
    cursors = set()
    for offset, page in enumerate(pages):
        seen.update(_check_catalog_slice(name, page, expected, 1, offset))
        if cursor := page.get("nextCursor"):
            assert cursor not in cursors, "incorrect catalog continuation"
            cursors.add(cursor)
    assert seen == expected, "incorrect catalog item identities"
