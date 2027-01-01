import { formatCount } from './format';

const list = new Intl.ListFormat('en', { type: 'conjunction' });

/** "a, b and 4 more" */
export function listed(names: string[], max = 3): string {
  // One more name takes no more space than "1 more".
  if (names.length <= max + 1) return list.format(names);
  return list.format([...names.slice(0, max), `${formatCount(names.length - max)} more`]);
}

export const sentence = (text: string): string => (/[.!?]$/.test(text) ? text : `${text}.`);
