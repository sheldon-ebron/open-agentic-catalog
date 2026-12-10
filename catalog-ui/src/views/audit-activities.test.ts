import { expect, it, vi } from "vitest";
import { findAuditActivities, isKnownAuditAction } from "./audit-activities";

vi.mock("../api/audit-actions.generated", async (original) => {
  const actual =
    await original<typeof import("../api/audit-actions.generated")>();
  return {
    auditActionIds: [
      ...actual.auditActionIds,
      "future_workflow.action_recorded",
    ],
  };
});

it("keeps a registered action discoverable before its workflow has a dedicated group", () => {
  const action = "future_workflow.action_recorded";
  expect(isKnownAuditAction(action)).toBe(true);

  const result = findAuditActivities("  MORE.activities\trecorded ", "");
  expect(result.hasMatches).toBe(true);
  expect(result.groups).toMatchObject([
    {
      label: "More activities",
      options: [{ id: action, label: "future workflow action recorded" }],
    },
  ]);
});
