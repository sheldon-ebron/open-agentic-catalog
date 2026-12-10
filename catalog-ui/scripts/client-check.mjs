import { readFile, writeFile } from "node:fs/promises";
import { renderClientSources } from "./client-sources.mjs";

const sources = await renderClientSources();
for (const [name, content] of Object.entries(sources)) {
  const path = new URL(`../src/api/${name}`, import.meta.url);
  if (process.argv[2] === "--write") {
    await writeFile(path, content);
  } else {
    const checkedIn = await readFile(path, "utf8").catch((error) => {
      if (error.code !== "ENOENT") throw error;
    });
    if (checkedIn !== content)
      throw new Error(
        `UI API output ${name} is missing or out of date. Run npm run generate in catalog-ui/.`,
      );
  }
}
