import { Readable } from "node:stream";
import { pipeline } from "node:stream/promises";
import { lcov, spec } from "node:test/reporters";

// Three CLI reporters exceed Node's TestsStream listener limit. Keep JUnit
// separate and feed both built-in coverage views from the same test events.
export default async function* report(source) {
  const events = Readable.from(source);
  const coverage = lcov();
  const printed = pipeline(events, spec(), process.stdout, { end: false });
  printed.catch((error) => coverage.destroy(error));
  yield* events.pipe(coverage);
  await printed;
}
