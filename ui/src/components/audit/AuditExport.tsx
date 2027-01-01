import { AlertTriangle, Download as DownloadIcon } from 'lucide-react';
import { exportName, saveFile } from '@/lib/auditExport';
import { pluralCount } from '@/lib/format';
import type { AuditFilters } from '@/lib/v2/api';
import { isProblem } from '@/lib/v2/client';
import { errorMessage } from '../detail/usageQueries';
import { Button } from '../ui/button';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '../ui/dropdown-menu';
import type { useAuditExport } from './useAuditExport';

type Export = ReturnType<typeof useAuditExport>;

export function ExportButton({ start, state, filters, disabled }: Export & { filters: AuditFilters; disabled?: boolean }) {
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="outline" size="sm" disabled={disabled || state.step === 'running'} aria-label="Download">
          <DownloadIcon /> <span className="hidden sm:inline">Download</span>
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <DropdownMenuItem onSelect={() => start('csv', filters)}>CSV, for a spreadsheet</DropdownMenuItem>
        <DropdownMenuItem onSelect={() => start('jsonl', filters)}>JSON Lines, with everything</DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

/** How far the download is, and whether everything arrived. */
export function ExportStatus({ state, start, reset }: Export) {
  if (state.step === 'idle') return null;
  if (state.step === 'running') {
    return (
      <div className="flex flex-wrap items-center gap-3 rounded-lg border border-border bg-card px-5 py-2.5 text-13">
        <span role="status">Downloading the matching events: {pluralCount(state.events, 'event')} so far</span>
        <Button variant="outline" size="sm" onClick={reset}>
          Cancel
        </Button>
      </div>
    );
  }
  if (state.step === 'done') {
    return (
      <div className="flex flex-wrap items-center gap-3 rounded-lg border border-good/30 bg-good/10 px-5 py-2.5 text-13 text-good">
        <span role="status">Downloaded {pluralCount(state.events, 'event')}. Nothing is missing.</span>
        <Button variant="ghost" size="sm" onClick={reset}>
          Close
        </Button>
      </div>
    );
  }
  const again = () => start(state.format, state.filters);
  return (
    <div role="alert" className="rounded-lg border border-warn/30 bg-warn/10 px-5 py-3 text-13">
      <p className="flex items-start gap-2 text-warn">
        <AlertTriangle aria-hidden className="mt-0.5 h-4 w-4 shrink-0" />
        <span className="min-w-0 [overflow-wrap:anywhere]">
          {state.step === 'incomplete'
            ? state.download.events === 0
              ? 'The download broke off before any event arrived.'
              : `The download broke off after ${pluralCount(state.download.events, 'event')}, so older ones are missing.`
            : isProblem(state.error, 'too_many_exports')
              ? 'Others are downloading the audit log right now, and the server allows only two downloads at once. Try again in a moment.'
              : `Could not download the audit log: ${errorMessage(state.error)}`}
        </span>
      </p>
      <div className="mt-3 flex flex-wrap gap-2 pl-6">
        <Button variant="outline" size="sm" onClick={again}>
          Try again
        </Button>
        {state.step === 'incomplete' && state.download.events > 0 && (
          <Button variant="outline" size="sm" onClick={() => saveFile(state.download.blob, exportName(state.format, false))}>
            Save the incomplete file
          </Button>
        )}
        <Button variant="ghost" size="sm" onClick={reset}>
          Close
        </Button>
      </div>
    </div>
  );
}
