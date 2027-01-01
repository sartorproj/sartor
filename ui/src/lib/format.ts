/** Display helpers shared by the ops-console views. They never return NaN, Infinity, "undefined" or "null". */

export type Tone = 'good' | 'warn' | 'bad' | 'info' | 'neutral';

/** Messages of the server begin in lower case when they come from an error. */
export const sentence = (text: string): string => text.replace(/^[a-z]+(?=[\s,:])/, (word) => word.charAt(0).toUpperCase() + word.slice(1));

export const DASH = '—';
/** U+2212, which lines up with "+" in tabular figures. */
export const MINUS = '−';

/** The local date and time of an RFC 3339 time. */
export const when = (time: string): string => new Date(time).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });

export function isFiniteNumber(value: unknown): value is number {
  return typeof value === 'number' && Number.isFinite(value);
}

const grouped = (digits: number) =>
  new Intl.NumberFormat('en-US', { minimumFractionDigits: digits, maximumFractionDigits: digits });
const compact = new Intl.NumberFormat('en-US', { notation: 'compact', maximumFractionDigits: 1 });

function magnitude(abs: number): string {
  if (abs >= 1e15) return abs.toExponential(1).replace('e+', 'e');
  if (abs >= 1e6) return compact.format(abs);
  if (abs >= 100) return grouped(0).format(abs);
  if (abs >= 1) return grouped(1).format(abs);
  if (abs >= 0.01) return grouped(2).format(abs);
  return grouped(3).format(abs);
}

/**
 * An amount with precision that adapts to its size: "1,184", "14.0", "0.25",
 * "0.005", "12.3M", "1.2e18"; non-zero values below 0.001 become "<0.001".
 */
export function formatAmount(value: number | null | undefined): string {
  if (!isFiniteNumber(value)) return DASH;
  if (value === 0) return '0';
  const abs = Math.abs(value);
  if (abs < 0.0005) return value < 0 ? `>${MINUS}0.001` : '<0.001';
  return `${value < 0 ? MINUS : ''}${magnitude(abs)}`;
}

/** Like formatAmount, but 10,000 and above become "48.9K" so KPI tiles stay narrow. */
export function formatCompactAmount(value: number | null | undefined): string {
  if (isFiniteNumber(value) && Math.abs(value) >= 1e4 && Math.abs(value) < 1e15) return `${value < 0 ? MINUS : ''}${compact.format(Math.abs(value))}`;
  return formatAmount(value);
}

/** A signed change, e.g. "+1.6", "−7.2", "0". */
export function formatSignedAmount(value: number | null | undefined): string {
  if (!isFiniteNumber(value)) return DASH;
  if (value === 0) return '0';
  const abs = Math.abs(value);
  if (abs < 0.0005) return value < 0 ? `>${MINUS}0.001` : '<+0.001';
  return `${value < 0 ? MINUS : '+'}${magnitude(abs)}`;
}

export function formatSignedCompactAmount(value: number | null | undefined): string {
  if (isFiniteNumber(value) && Math.abs(value) >= 1e4 && Math.abs(value) < 1e15) return `${value < 0 ? MINUS : '+'}${compact.format(Math.abs(value))}`;
  return formatSignedAmount(value);
}

export function formatCount(value: number | null | undefined): string {
  if (!isFiniteNumber(value)) return DASH;
  return grouped(0).format(Math.round(value));
}

/** A signed percentage change, e.g. "−35.0%", "+12.5%", "+12K%"; non-finite values become a dash. */
export function formatChangePercent(change: number | null | undefined): string {
  if (!isFiniteNumber(change)) return DASH;
  if (change === 0) return '0.0%';
  const abs = Math.abs(change);
  const sign = change < 0 ? MINUS : '+';
  if (abs < 0.05) return `${change < 0 ? `>${MINUS}` : '<+'}0.1%`;
  if (abs >= 10000) return `${sign}${compact.format(abs)}%`;
  return `${sign}${grouped(abs >= 1000 ? 0 : 1).format(abs)}%`;
}

/**
 * The server's netPercent is the share of requests freed (positive) or added
 * (negative); the UI shows the change of the requests, so a 35% saving is
 * "−35.0%". null stays null so it renders as a dash.
 */
export function requestChangePercent(netPercent: number | null | undefined): number | null {
  return isFiniteNumber(netPercent) ? (netPercent === 0 ? 0 : -netPercent) : null;
}

/** Green for a decrease of requests, amber for an increase. */
export function changeTone(change: number | null | undefined): Tone {
  if (!isFiniteNumber(change) || change === 0) return 'neutral';
  return change < 0 ? 'good' : 'warn';
}

export const TONE_TEXT: Record<Tone, string> = {
  good: 'text-good',
  warn: 'text-warn',
  bad: 'text-bad',
  info: 'text-info',
  neutral: 'text-muted-foreground',
};

/** A text value for display: trimmed strings as-is, finite numbers stringified, anything else the fallback. */
export function displayText(value: unknown, fallback = DASH): string {
  if (typeof value === 'string') return value.trim() || fallback;
  if (isFiniteNumber(value)) return String(value);
  return fallback;
}

/** "policies", "statuses", "clusters" */
export const plural = (noun: string): string => (/[^aeiou]y$/i.test(noun) ? `${noun.slice(0, -1)}ies` : /(s|x|z|ch|sh)$/i.test(noun) ? `${noun}es` : `${noun}s`);

/** "1 Tailoring", "3 Tailorings"; anything that is not a finite count reads as zero. */
export function pluralCount(value: unknown, noun: string): string {
  const n = isFiniteNumber(value) && value > 0 ? Math.round(value) : 0;
  return `${formatCount(n)} ${n === 1 ? noun : plural(noun)}`;
}

const compactCurrency = new Intl.NumberFormat('en-US', { notation: 'compact', maximumFractionDigits: 2 });

/** Dollars: "$12.40", "$3.52K", "$1.2M", "−$5.00"; amounts below $1 keep `smallDigits` decimals. */
export function formatUsd(value: unknown, smallDigits = 2): string {
  if (!isFiniteNumber(value)) return DASH;
  const abs = Math.abs(value);
  const sign = value < 0 ? MINUS : '';
  if (abs >= 1e15) return `${sign}$${abs.toExponential(1).replace('e+', 'e')}`;
  if (abs >= 1000) return `${sign}$${compactCurrency.format(abs)}`;
  return `${sign}$${abs.toFixed(abs !== 0 && abs < 1 ? smallDigits : 2)}`;
}
