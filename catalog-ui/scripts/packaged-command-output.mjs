import { StringDecoder } from "node:string_decoder";

/** Read the JSON array or newline-delimited objects from Compose ps. */
export function parseComposePS(text) {
  const value = text.trim();
  if (!value) return [];
  if (value.startsWith("[")) return JSON.parse(value);
  return value.split("\n").map((line) => JSON.parse(line));
}

// Count raw bytes across both pipes. OIDC login consumes cumulative stderr
// while the child is still waiting for the user to complete authorization.
export function captureCommandOutput(child, onLimit, onDiagnostic) {
  const result = { stdout: "", stderr: "", exceeded: false };
  let bytes = 0;
  for (const name of ["stdout", "stderr"]) {
    const decoder = new StringDecoder("utf8");
    function append(text) {
      if (!text) return;
      result[name] += text;
      if (name === "stderr") onDiagnostic?.(result.stderr);
    }
    child[name].on("data", (chunk) => {
      if (result.exceeded) return;
      bytes += chunk.length;
      if (bytes > 8 << 20) {
        result.exceeded = true;
        onLimit();
      } else append(decoder.write(chunk));
    });
    child[name].once("end", () => {
      if (!result.exceeded) append(decoder.end());
    });
  }
  return result;
}
