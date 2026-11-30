// Shared disposable inputs for qualification with the installed API validators.
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";

export function fixture() {
  return {
    openapi: "3.1.0", info: { title: "Qualification fixture", version: "1" },
    tags: [{ name: "items", description: "Fixture operations" }],
    paths: {
      "/items": {
        parameters: [{ name: "mode", in: "query", schema: { type: "string", enum: ["a", "b"] } }],
        get: { operationId: "listItems", summary: "List items", tags: ["items"], security: [],
          responses: { "200": { description: "Items", content: { "application/json": {
            schema: { $ref: "#/components/schemas/Item" }, example: { name: "a" },
          } } } },
        },
      },
    },
    components: { schemas: { Item: { type: "object", required: ["name"], properties: { name: { type: "string", enum: ["a", "b"] } } } } },
  };
}
export async function owned(fn) {
  const dir = await mkdtemp(path.join(tmpdir(), "catalog-api-tool-test-"));
  const file = async (name, document) => {
    const filename = path.join(dir, name + ".json");
    await writeFile(filename, JSON.stringify(document));
    return filename;
  };
  try { return await fn(dir, file); }
  finally { await rm(dir, { recursive: true, force: true }); }
}
