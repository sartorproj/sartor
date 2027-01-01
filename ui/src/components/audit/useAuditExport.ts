import { useEffect, useRef, useState } from 'react';
import { exportName, readExport, saveFile, type Download } from '@/lib/auditExport';
import { apiV2, type AuditFilters, type ExportFormat } from '@/lib/v2/api';

type State =
  | { step: 'idle' }
  | { step: 'running'; events: number }
  | { step: 'done'; events: number }
  | { step: 'incomplete'; download: Download; format: ExportFormat; filters: AuditFilters }
  | { step: 'failed'; error: unknown; format: ExportFormat; filters: AuditFilters };

/** The state of a download, and what starts and stops it. */
export function useAuditExport() {
  const [state, setState] = useState<State>({ step: 'idle' });
  const running = useRef<AbortController>(undefined);
  useEffect(() => () => running.current?.abort(), []);

  const start = async (format: ExportFormat, filters: AuditFilters) => {
    running.current?.abort();
    const control = new AbortController();
    running.current = control;
    const set = (next: State) => !control.signal.aborted && setState(next);
    set({ step: 'running', events: 0 });
    try {
      const stream = await apiV2.exportAuditEvents(filters, format, control.signal);
      let shownAt = 0;
      const download = await readExport(stream, format, (events) => {
        if (Date.now() - shownAt < 200) return;
        shownAt = Date.now();
        set({ step: 'running', events });
      });
      if (control.signal.aborted) return;
      if (download.complete) {
        saveFile(download.blob, exportName(format, true));
        set({ step: 'done', events: download.events });
      } else set({ step: 'incomplete', download, format, filters });
    } catch (error) {
      set({ step: 'failed', error, format, filters });
    }
  };
  const reset = () => {
    running.current?.abort();
    setState({ step: 'idle' });
  };
  return { state, start, reset };
}
