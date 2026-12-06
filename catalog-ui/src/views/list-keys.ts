/** Distinguish identical siblings without tying different values to their positions. */
export function keyedOccurrences<T>(
  values: readonly T[],
  identityOf: (value: T) => string,
) {
  const counts = new Map<string, number>();
  return values.map((value) => {
    const identity = identityOf(value);
    const occurrence = counts.get(identity) ?? 0;
    counts.set(identity, occurrence + 1);
    return { value, key: `${identity.length}:${identity}:${occurrence}` };
  });
}
