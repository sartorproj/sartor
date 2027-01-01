/** The address with some parameters changed; the others stay, also those that another part of the page has. */
export function withParams(current: URLSearchParams, change: Record<string, string | undefined>): URLSearchParams {
  const next = new URLSearchParams(current);
  for (const [name, value] of Object.entries(change)) {
    if (value === undefined || value === '') next.delete(name);
    else next.set(name, value);
  }
  return next;
}

/** The address with everything that `names` own replaced by what `part` has. */
export function replaceParams(current: URLSearchParams, names: readonly string[], part: URLSearchParams): URLSearchParams {
  const next = new URLSearchParams(current);
  for (const name of names) next.delete(name);
  for (const [name, value] of part) next.append(name, value);
  return next;
}
