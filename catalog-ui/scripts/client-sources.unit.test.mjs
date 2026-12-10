import assert from "node:assert/strict";
import { test } from "node:test";
import { renderClientSources } from "./client-sources.mjs";

function documentWithActions(
  actions,
  { version = 1, definitions = 1, maxLength = 160 } = {},
) {
  return {
    openapi: "3.1.0",
    info: { title: "Test", version: "1.0.0" },
    paths: {},
    components: {
      schemas: {
        AuditEvent: {
          type: "object",
          properties: { formatVersion: { type: "integer", const: version } },
          allOf: Array.from({ length: definitions }, () => ({
            properties: { action: { maxLength, enum: actions } },
          })),
        },
        OtherEvent: {
          type: "object",
          properties: { action: { enum: ["irrelevant.action"] } },
        },
      },
    },
  };
}

test("generates action IDs from only the current AuditEvent enum", async () => {
  const longestAction = `job.${"x".repeat(156)}`;
  const contract = documentWithActions([
    "job.retried",
    "source.sync.completed",
    longestAction,
  ]);
  contract.components.schemas.AuditEvent.allOf.unshift({
    properties: { actor: { maxLength: 512 } },
  });
  const sources = await renderClientSources(contract);
  assert.match(sources["schema.d.ts"], /AuditEvent:/);
  assert.deepEqual(sources["audit-actions.generated.ts"].split("\n").slice(1), [
    "export const auditActionIds = [",
    '  "job.retried",',
    '  "source.sync.completed",',
    `  "${longestAction}",`,
    "] as const;",
    "",
  ]);
});

test("rejects a missing, ambiguous or invalid current action enum", async () => {
  const unconstrained = documentWithActions(["audit.events_read"]);
  delete unconstrained.components.schemas.AuditEvent.allOf;
  for (const [fixture, failure] of [
    [unconstrained, /one version-1/],
    [
      documentWithActions(["audit.events_read"], { version: 2 }),
      /unambiguous version-1/,
    ],
    [
      documentWithActions(["audit.events_read"], { definitions: 0 }),
      /one version-1/,
    ],
    [
      documentWithActions(["audit.events_read"], { definitions: 2 }),
      /one version-1/,
    ],
    [documentWithActions([]), /Invalid version-1/],
    [documentWithActions("audit.events_read"), /Invalid version-1/],
    [
      documentWithActions(["audit.events_read"], { maxLength: 160.5 }),
      /Invalid version-1/,
    ],
    [
      documentWithActions(["audit.events_read", "audit.events_read"]),
      /Invalid version-1/,
    ],
    [documentWithActions(["Audit.Events"]), /Invalid version-1/],
    [documentWithActions(["audit.invalid\n"]), /Invalid version-1/],
    [documentWithActions([null]), /Invalid version-1/],
    [documentWithActions([`audit.${"a".repeat(160)}`]), /Invalid version-1/],
  ])
    await assert.rejects(renderClientSources(fixture), failure);
});
