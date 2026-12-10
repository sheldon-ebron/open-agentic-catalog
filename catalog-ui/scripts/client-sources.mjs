import openapiTS, { astToString, COMMENT_HEADER } from "openapi-typescript";

const contractURL = new URL(
  "../../api/openapi/control-v1.yaml",
  import.meta.url,
);
const auditEventPath = "#/components/schemas/AuditEvent";
const auditActionPattern = /^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$/;

export async function renderClientSources(contract = contractURL) {
  const actionLists = new Set();
  const ast = await openapiTS(contract, {
    transform(schema, { path }) {
      if (
        path !== auditEventPath ||
        schema.properties?.formatVersion?.const !== 1
      )
        return;
      const definitions = (schema.allOf ?? [])
        .map((part) => part.properties?.action)
        .filter((action) => action && "enum" in action);
      if (definitions.length !== 1)
        throw new Error("Expected one version-1 AuditEvent action enum");
      const [{ enum: actions, maxLength }] = definitions;
      if (
        !Array.isArray(actions) ||
        !actions.length ||
        !Number.isInteger(maxLength) ||
        actions.some(
          (action) =>
            typeof action !== "string" ||
            action.length > maxLength ||
            !auditActionPattern.test(action),
        ) ||
        new Set(actions).size !== actions.length
      )
        throw new Error("Invalid version-1 AuditEvent action enum");
      // The generator can visit the same schema from multiple references.
      actionLists.add(
        actions.map((action) => `  ${JSON.stringify(action)},\n`).join(""),
      );
    },
  });
  if (actionLists.size !== 1)
    throw new Error("Expected an unambiguous version-1 AuditEvent action enum");
  return {
    "schema.d.ts": COMMENT_HEADER + astToString(ast),
    "audit-actions.generated.ts":
      "// Generated from api/openapi/control-v1.yaml. Run npm run generate to update.\n" +
      `export const auditActionIds = [\n${[...actionLists][0]}] as const;\n`,
  };
}
