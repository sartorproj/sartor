const MAX = 200;

/** What metrics backends answer to a query that is over a limit. */
const TOO_LARGE = /(query|queries|it)\b[^.]{0,80}\b(memory|too many samples|too many (data )?points|maxSamples|maxMemory)|(exceed|over|hit)[^.]{0,40}\bmemory\b|MEMORY_LIMIT_EXCEEDED/i;
const METRICS = /metric|promql|query|samples|quer(y|ies)_range/i;

export interface ServerText {
  /** At most two lines. */
  short: string;
  /** All that the server said, when that is more. */
  full?: string;
}

/** An error of the server in few words. Those of a metrics backend can have a whole query or a page of HTML in them. */
export function serverText(message: string): ServerText {
  const full = message.trim();
  const line = full.replace(/\s+/g, ' ');
  if (/client.error: 422$/i.test(line)) return { short: 'The metrics backend refused a query without a reason (HTTP 422).', full };
  if (line.length <= MAX) return { short: line };
  if (TOO_LARGE.test(line) && METRICS.test(line)) return { short: 'A query needs more memory than the metrics backend allows.', full };
  const cut = line.slice(0, MAX - 40);
  return { short: `${cut.slice(0, Math.max(cut.lastIndexOf(' '), MAX / 2)).replace(/[\s:,;{("'[]+$/, '')}…`, full };
}
