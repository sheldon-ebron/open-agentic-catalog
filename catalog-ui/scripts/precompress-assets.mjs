import { mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { dirname, join } from "node:path";
import { gzipSync } from "node:zlib";

export const gzipAssetDirectory = "encoded/gzip";

export function isCompressibleAsset(name) {
  return /^assets\/[A-Za-z0-9_.-]+-[A-Za-z0-9_-]{8}\.(?:js|css)$/.test(name);
}

export function precompressAssets() {
  return {
    name: "catalog-precompress-assets",
    apply: "build",
    async writeBundle({ dir }, bundle) {
      if (!dir)
        throw new Error("UI asset compression requires an output directory");
      const output = join(dir, gzipAssetDirectory);
      await rm(output, { recursive: true, force: true });
      // Vite has written the final bytes, including CSS minification and chunk references.
      for (const name of Object.keys(bundle).filter(isCompressibleAsset)) {
        const original = await readFile(join(dir, name));
        const compressed = gzipSync(original);
        if (compressed.length >= original.length) continue;
        const destination = join(output, name + ".gz");
        await mkdir(dirname(destination), { recursive: true });
        await writeFile(destination, compressed);
      }
    },
  };
}
