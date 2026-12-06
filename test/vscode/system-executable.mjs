import { accessSync, constants, realpathSync, statSync } from "node:fs";
import { dirname } from "node:path";

/** Select a host executable from the Linux fixture's protected system directories. */
export function systemExecutable(path) {
  try {
    const directory = dirname(path);
    if (directory !== "/usr/bin" && directory !== "/usr/sbin") {
      throw new Error("Expected a Linux system directory");
    }
    const resolved = realpathSync(path);
    if (dirname(resolved) !== directory) {
      throw new Error("Executable resolved outside its system directory");
    }
    for (const parent of ["/", "/usr", directory]) {
      const state = statSync(parent);
      if (!state.isDirectory() || state.uid !== 0 || state.mode & 0o022) {
        throw new Error("Unprotected system directory");
      }
    }
    const state = statSync(resolved);
    if (!state.isFile() || state.uid !== 0 || state.mode & 0o022) {
      throw new Error("Unprotected system executable");
    }
    accessSync(resolved, constants.X_OK);
    return resolved;
  } catch (cause) {
    throw new Error(
      `VS Code qualification requires a trusted executable at ${path}`,
      { cause },
    );
  }
}
