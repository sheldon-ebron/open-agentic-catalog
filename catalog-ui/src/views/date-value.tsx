/** Readable dates retain the original timestamp for exact inspection. */
export function DateValue({ value }: { readonly value: string }) {
  return (
    <time dateTime={value} title={value}>
      {new Date(value).toLocaleString()}
    </time>
  );
}
