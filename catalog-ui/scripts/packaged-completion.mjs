export const composeCompletionLine =
  "Packaged Compose journeys and cleanup completed";

export function requireComposeJourneys(mounts, publisherCompleted) {
  if (
    mounts.length !== 2 ||
    !mounts.includes("") ||
    !mounts.includes("/browser") ||
    !publisherCompleted
  )
    throw new Error("Packaged Compose journey completion is missing");
}

// Node may deliver one stdout line in several events. Match in place so even
// an arbitrarily long unrelated line leaves no private text in the observer.
export function requiredComposeCompletion(file) {
  let offset = 0;
  let completed = 0;
  return {
    observe({ type, data }) {
      if (type !== "test:stdout" || data.file !== file) return;
      for (const char of data.message) {
        if (char === "\n") {
          if (offset === composeCompletionLine.length) completed++;
          offset = 0;
        } else if (char === composeCompletionLine[offset]) offset++;
        else offset = -1;
      }
    },
    finish() {
      if (completed !== 1)
        throw new Error("Missing or duplicate packaged Compose completion");
    },
  };
}
