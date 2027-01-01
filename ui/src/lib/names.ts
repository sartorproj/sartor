/**
 * Whether the pattern, where `*` stands for any characters, matches the name. A name that is a pattern itself matches
 * only when all that it stands for would.
 */
export function covers(glob: string, name: string): boolean {
  const parts = glob.split('*');
  if (parts.length === 1) return glob === name;
  const first = parts[0];
  const last = parts[parts.length - 1];
  if (!name.startsWith(first) || name.length < first.length + last.length || !name.endsWith(last)) return false;
  let pos = first.length;
  const end = name.length - last.length;
  for (let i = 1; i < parts.length - 1; i++) {
    const part = parts[i];
    const found = name.indexOf(part, pos);
    if (found < 0 || found + part.length > end) return false;
    pos = found + part.length;
  }
  return true;
}

/** Whether both can match the same name. Two patterns with `*` are taken to. */
export const meet = (a: string, b: string): boolean => (a.includes('*') && b.includes('*')) || covers(a, b) || covers(b, a);
