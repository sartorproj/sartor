import { useState } from 'react';
import { useInfiniteQuery, useQueryClient, type InfiniteData } from '@tanstack/react-query';
import { RefreshCw } from 'lucide-react';
import { useSearchParams } from 'react-router';
import { AccessGate } from '@/components/access/AccessGate';
import { ApiProblem } from '@/components/ApiProblem';
import { AuditEvents } from '@/components/audit/AuditEvents';
import { ExportButton, ExportStatus } from '@/components/audit/AuditExport';
import { AuditFilterBar, type SetFilters } from '@/components/audit/AuditFilterBar';
import { useAuditExport } from '@/components/audit/useAuditExport';
import { errorMessage } from '@/components/detail/usageQueries';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { keepsAudit, mayReadAudit, policyClusters } from '@/lib/access';
import { auditFilters, uniqueEvents } from '@/lib/audit';
import { formatCount } from '@/lib/format';
import { useSelectedClusters, useServer } from '@/lib/server';
import type { Schemas } from '@/lib/v2/client';
import { auditEventsQuery } from '@/lib/v2/queries';

type Pages = InfiniteData<Schemas['AuditEventList'], string | undefined>;

export default function AuditLog() {
  const { info, showClusters } = useServer();
  const client = useQueryClient();
  const [selected] = useSelectedClusters();
  const [params, setParams] = useSearchParams();
  // "Last hour" counts from when it was chosen. New events come on top of it.
  const [now, setNow] = useState(() => Date.now());
  const { filters, range, error: wrong } = auditFilters(params, selected, now);
  const may = mayReadAudit(info) && keepsAudit(info);
  const query = auditEventsQuery(filters);
  const { data, error, refetch, isFetching, hasNextPage, fetchNextPage, isFetchingNextPage, isFetchNextPageError } = useInfiniteQuery({ ...query, enabled: may && !wrong });
  const download = useAuditExport();

  const set: SetFilters = (patch) => {
    if (patch.range !== undefined) setNow(Date.now());
    setParams(() => {
      // The router's own value is that of the last render, so a second filter set right after would drop the first.
      const next = new URLSearchParams(window.location.search);
      for (const [name, value] of Object.entries(patch)) {
        if (value) next.set(name, value);
        else next.delete(name);
      }
      return next;
    });
  };
  // Only the newest page is read again; the others would have to be, too.
  const refresh = () => {
    client.setQueryData<Pages>(query.queryKey, (old) => old && { pages: old.pages.slice(0, 1), pageParams: old.pageParams.slice(0, 1) });
    void refetch();
  };

  const limit = policyClusters(info);
  const events = data && uniqueEvents(data.pages);
  let list;
  if (wrong) {
    list = (
      <p role="alert" className="text-13 text-bad">
        {wrong}
      </p>
    );
  } else if (!events) list = error ? <ApiProblem error={error} what="the audit log" onRetry={refetch} /> : <Panel flush><Loading what="the audit log" /></Panel>;
  else if (events.length === 0) {
    const filtered = selected.length > 0 || Object.values(filters).some(Boolean);
    list = (
      <Panel flush>
        <State kind={filtered ? 'noMatch' : 'empty'} title={filtered ? 'No events like this' : 'No events yet'}>
          {filters.actor || filters.object ? 'Names and ids have to match exactly. ' : ''}Old events are deleted after the time that the server is set to.
        </State>
      </Panel>
    );
  } else {
    list = (
      <>
        <AuditEvents events={events} showCluster={showClusters} set={set} operationId={filters.operationId} />
        {error && (
          <p role="alert" className="text-xs text-warn [overflow-wrap:anywhere]">
            Could not load {isFetchNextPageError ? 'older' : 'the latest'} events: {errorMessage(error)}
          </p>
        )}
        <div className="flex flex-wrap items-center gap-3 text-xs text-muted-foreground">
          {hasNextPage && (
            <Button variant="outline" size="sm" disabled={isFetching} onClick={() => fetchNextPage()}>
              {isFetchingNextPage ? 'Loading…' : 'Load older events'}
            </Button>
          )}
          <span role="status">
            {formatCount(events.length)} {hasNextPage ? 'newest events shown' : events.length === 1 ? 'event, and no more' : 'events, and no more'}
          </span>
        </div>
      </>
    );
  }

  return (
    <Page
      title="Audit log"
      sentence="Who did what, newest first."
      clusters={may ? 'switch' : undefined}
      actions={
        may && (
          <>
            <Button variant="ghost" size="sm" aria-label="Refresh" title="Refresh" disabled={isFetching || !!wrong} onClick={refresh}>
              <RefreshCw className={isFetching && !isFetchingNextPage ? 'animate-spin' : undefined} />
            </Button>
            <ExportButton {...download} filters={filters} disabled={!!wrong || !data} />
          </>
        )
      }
    >
      <AccessGate page="audit">
        <AuditFilterBar filters={filters} range={range} set={set} />
        {limit && <p className="text-xs text-muted-foreground [overflow-wrap:anywhere]">Only events in {limit.join(', ')} are here, because you administer only these clusters. Events outside a single cluster, such as those about API keys, are missing.</p>}
        <ExportStatus {...download} />
        {list}
      </AccessGate>
    </Page>
  );
}
