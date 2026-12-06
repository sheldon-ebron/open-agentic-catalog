import { useLayoutEffect, useRef } from "react";
import { Field } from "./workspace";
import { useEditorRowKeys } from "./editor-row-keys";

function sameValues(left: string[], right: string[]) {
  return (
    left === right ||
    (left.length === right.length &&
      left.every((value, i) => value === right[i]))
  );
}

// A sibling control can append values or remove all occurrences of a value.
function retainedRows(previous: string[], value: string[]) {
  if (previous.length === value.length) return [];
  const count = Math.min(previous.length, value.length);
  const retained: number[] = [];
  for (const [index, entry] of previous.entries()) {
    if (retained.length === count) break;
    if (entry === value[retained.length]) retained.push(index);
  }
  return retained.length === count ? retained : [];
}

/** One row is one value: commas and embedded whitespace are never separators. */
export function ValueList({
  id,
  label,
  itemLabel,
  value,
  onChange,
  maximum,
  length,
  hint,
  clearable = false,
  required = true,
  preserveExternalEdits = false,
}: {
  readonly id: string;
  readonly label: string;
  readonly itemLabel: string;
  readonly value: string[];
  readonly onChange: (value: string[]) => void;
  readonly maximum: number;
  readonly length: number;
  readonly hint?: string;
  readonly clearable?: boolean;
  readonly required?: boolean;
  readonly preserveExternalEdits?: boolean;
}) {
  const container = useRef<HTMLFieldSetElement>(null);
  const add = useRef<HTMLButtonElement>(null);
  const focus = useRef<number | null>(null);
  const rows = useEditorRowKeys(id);
  const previous = useRef(value);
  const edit = useRef<
    { next: string[]; remove?: number; focus?: number } | undefined
  >(undefined);
  // The parent can reparse the array or refuse an edit. Move tokens only when
  // the controlled value reflects the requested change.
  if (!sameValues(previous.current, value)) {
    const pending = edit.current;
    if (pending && sameValues(pending.next, value)) {
      if (pending.remove !== undefined) rows.remove(pending.remove);
      focus.current = pending.focus ?? null;
      if (!value.length) rows.retain([]);
    } else {
      rows.retain(
        preserveExternalEdits ? retainedRows(previous.current, value) : [],
      );
      focus.current = null;
    }
    previous.current = value;
    edit.current = undefined;
  }
  // Resolve a requested row against the DOM from the same commit, before a
  // subsequent interaction can replace that request.
  useLayoutEffect(() => {
    edit.current = undefined;
    if (focus.current === null) return;
    const index = Math.min(focus.current, value.length - 1);
    if (index < 0) add.current!.focus();
    else container.current!.querySelectorAll("textarea").item(index).focus();
    focus.current = null;
  });
  function change(
    next: string[],
    options: { remove?: number; focus?: number } = {},
  ) {
    edit.current = { next, ...options };
    onChange(next);
  }
  return (
    <fieldset ref={container} className="workspace-panel">
      <legend>{label}</legend>
      <p className="muted">
        {hint} One row is one value, including any comma. {value.length} /{" "}
        {maximum} values; up to {length} characters each. Remove a row to remove
        its value.
      </p>
      {value.map((item, index) => (
        <div key={rows.key(index)} className="value-row">
          <Field
            label={`${itemLabel} ${index + 1}`}
            hint="Commas are literal, not separators."
          >
            <textarea
              id={index ? `${id}-${index}` : id}
              rows={1}
              required={required}
              maxLength={length * 2}
              value={item}
              onChange={(event) =>
                change(
                  value.map((old, at) =>
                    at === index ? event.target.value : old,
                  ),
                )
              }
            />
          </Field>
          <button
            type="button"
            onClick={() => {
              change(
                value.filter((_, at) => at !== index),
                {
                  remove: index,
                  focus: Math.min(index, value.length - 2),
                },
              );
            }}
          >
            Remove {itemLabel.toLowerCase()} {index + 1}
          </button>
        </div>
      ))}
      <button
        ref={add}
        type="button"
        id={value.length ? `${id}-add` : id}
        disabled={value.length >= maximum}
        onClick={() => {
          change([...value, ""], { focus: value.length });
        }}
      >
        Add {itemLabel.toLowerCase()}
      </button>
      {clearable && value.length > 0 && (
        <button
          type="button"
          onClick={() => {
            change([], { focus: -1 });
          }}
        >
          Clear {label.toLowerCase()}
        </button>
      )}
    </fieldset>
  );
}
