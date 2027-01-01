import type { ExportFormat } from './v2/api';

const LF = 10;
const QUOTE = 34;
/** Far longer than the last row of a complete download. */
const LAST_ROW = 1024;
/** Chunks are put together from time to time, so that browsers can move them out of memory. */
const PART = 8 << 20;

const TYPES: Record<ExportFormat, string> = { jsonl: 'application/x-ndjson', csv: 'text/csv;charset=utf-8' };

/** The number of events that the last row of a complete download has; undefined when it is any other row. */
function eventsOf(row: string, format: ExportFormat): number | undefined {
  if (format === 'csv') {
    const match = /^complete,(\d+),*\r?$/.exec(row);
    return match ? Number(match[1]) : undefined;
  }
  try {
    const last = JSON.parse(row) as { complete?: unknown; events?: unknown } | null;
    return last?.complete === true && typeof last.events === 'number' ? last.events : undefined;
  } catch {
    return undefined;
  }
}

/** Finds the last row while the bytes pass by. A quoted field of CSV can have line breaks, so these end no row. */
export function rowReader(format: ExportFormat) {
  let row: number[] = [];
  let last = '';
  let rows = 0;
  let quoted = false;
  return {
    push(chunk: Uint8Array) {
      for (const byte of chunk) {
        if (byte === QUOTE && format === 'csv') quoted = !quoted;
        if (byte === LF && !quoted) {
          last = new TextDecoder().decode(new Uint8Array(row));
          row = [];
          rows++;
        } else if (row.length <= LAST_ROW) row.push(byte);
      }
    },
    /** How many events there were so far. */
    seen: () => Math.max(0, format === 'csv' ? rows - 1 : rows),
    /** The number of events if nothing is missing. */
    complete: () => (row.length === 0 ? eventsOf(last, format) : undefined),
  };
}

export interface Download {
  blob: Blob;
  events: number;
  complete: boolean;
}

/** Reads an export to its end, or as far as it comes. */
export async function readExport(stream: ReadableStream<Uint8Array>, format: ExportFormat, onEvents: (events: number) => void): Promise<Download> {
  const reader = stream.getReader();
  const rows = rowReader(format);
  const parts: Blob[] = [];
  let chunks: Uint8Array<ArrayBuffer>[] = [];
  let size = 0;
  const pack = () => {
    parts.push(new Blob(chunks));
    chunks = [];
    size = 0;
  };
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      chunks.push(value as Uint8Array<ArrayBuffer>);
      size += value.length;
      if (size >= PART) pack();
      rows.push(value);
      onEvents(rows.seen());
    }
  } catch {
    // The connection broke off. What came so far still has a use, and its last row tells that it isn't all.
  }
  pack();
  const events = rows.complete();
  return { blob: new Blob(parts, { type: TYPES[format] }), events: events ?? rows.seen(), complete: events !== undefined };
}

export function exportName(format: ExportFormat, complete: boolean, now = new Date()): string {
  const at = now.toISOString().slice(0, 16).replace(':', '');
  return `audit-log-${at}Z${complete ? '' : '-incomplete'}.${format}`;
}

export function saveFile(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = name;
  link.click();
  setTimeout(() => URL.revokeObjectURL(url), 60_000);
}
