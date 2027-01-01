import { useId, useMemo, useRef, useState, type KeyboardEvent } from 'react';
import { useNavigate } from 'react-router';
import { useQuery } from '@tanstack/react-query';
import { Search } from 'lucide-react';
import type { NavArea } from '@/areas/navigation';
import { formatCount, pluralCount } from '@/lib/format';
import { withClusters, workloadPath } from '@/lib/paths';
import { findPages, findWorkloads, type SearchHit } from '@/lib/search';
import { useSelectedClusters, useServer } from '@/lib/server';
import { cn } from '@/lib/utils';
import { workloadsQuery } from '@/lib/v2/queries';
import { Dialog, DialogContent, DialogDescription, DialogTitle } from './ui/dialog';

const MAX_WORKLOADS = 8;
const MAX_CLUSTERS = 5;

interface Group {
  label: string;
  hits: SearchHit[];
}

function SearchBox({ areas, onPick }: { areas: NavArea[]; onPick: (to: string) => void }) {
  const id = useId();
  const server = useServer();
  const [selected] = useSelectedClusters();
  const [text, setText] = useState('');
  const [active, setActive] = useState(0);
  const typed = text.trim() !== '';
  const { data: scan, error, isLoading } = useQuery({ ...workloadsQuery(), enabled: typed });

  const workloads = useMemo(() => findWorkloads(scan?.items ?? [], text), [scan, text]);
  const names = typed ? server.clusters.map((c) => c.name).filter((name) => name.toLowerCase().includes(text.trim().toLowerCase())) : [];
  const groups: Group[] = [
    { label: 'Pages', hits: findPages(areas, server, text).map((hit) => ({ ...hit, to: withClusters(hit.to, selected) })) },
    {
      label: 'Workloads',
      hits: workloads.slice(0, MAX_WORKLOADS).map((w) => {
        const to = workloadPath(w);
        return { id: `workload:${to}`, label: w.name, detail: [w.component, w.kind, w.namespace, server.showClusters && w.cluster].filter(Boolean).join(' · '), to: withClusters(to, selected) };
      }),
    },
    { label: 'Clusters', hits: server.showClusters ? names.slice(0, MAX_CLUSTERS).map((name) => ({ id: `cluster:${name}`, label: name, detail: 'Its workloads', to: withClusters('/workloads', [name]) })) : [] },
  ].filter((group) => group.hits.length > 0);
  const hits = groups.flatMap((group) => group.hits);
  const current = Math.min(active, hits.length - 1);
  const optionId = (index: number) => `${id}-${index}`;

  const notes = typed
    ? [
        isLoading && 'Looking for workloads…',
        !scan && error && "The workloads can't be searched now, because the server doesn't answer.",
        workloads.length > MAX_WORKLOADS && `${pluralCount(workloads.length - MAX_WORKLOADS, 'more workload')}. Add the namespace or the cluster to narrow it down.`,
        scan?.truncated && `Only the first ${formatCount(scan.items.length)} of ${formatCount(scan.total)} workloads are searched.`,
      ].filter((note): note is string => !!note)
    : [];

  const move = (to: number) => {
    setActive(to);
    document.getElementById(optionId(to))?.scrollIntoView({ block: 'nearest' });
  };
  const onKeyDown = (e: KeyboardEvent) => {
    // Enter ends a word of an input method first.
    if (e.nativeEvent.isComposing || hits.length === 0) return;
    if (e.key === 'ArrowDown') move((current + 1) % hits.length);
    else if (e.key === 'ArrowUp') move((current - 1 + hits.length) % hits.length);
    else if (e.key === 'Enter') onPick(hits[current].to);
    else return;
    e.preventDefault();
  };

  return (
    <>
      <div className="flex items-center gap-2.5 border-b border-border pl-4 pr-14">
        <Search aria-hidden className="size-4 shrink-0 text-muted-foreground" />
        <input
          role="combobox"
          aria-label="Search pages, workloads and clusters"
          aria-expanded={hits.length > 0}
          aria-controls={`${id}-list`}
          aria-activedescendant={hits.length > 0 ? optionId(current) : undefined}
          aria-autocomplete="list"
          autoComplete="off"
          spellCheck={false}
          placeholder="Search pages, workloads and clusters"
          value={text}
          onChange={(e) => {
            setText(e.target.value);
            setActive(0);
          }}
          onKeyDown={onKeyDown}
          className="h-13 min-w-0 flex-1 bg-transparent text-base outline-none placeholder:text-muted-foreground sm:text-sm"
        />
      </div>
      <div className="min-h-0 overflow-y-auto p-2">
        <div id={`${id}-list`} role="listbox" aria-label="Results">
          {groups.map((group) => (
            <div key={group.label} role="group" aria-label={group.label} className="pb-1">
              <div aria-hidden className="px-2 pb-1 pt-2 text-xs font-medium text-muted-foreground">
                {group.label}
              </div>
              {group.hits.map((hit) => {
                const index = hits.indexOf(hit);
                return (
                  <div
                    key={hit.id}
                    id={optionId(index)}
                    role="option"
                    aria-selected={index === current}
                    onMouseMove={() => index !== current && setActive(index)}
                    onClick={() => onPick(hit.to)}
                    className={cn('flex cursor-pointer items-baseline gap-3 rounded-md px-2 py-1.5 pointer-coarse:py-3', index === current && 'bg-accent text-accent-foreground')}
                  >
                    <span className="min-w-0 truncate font-medium">{hit.label}</span>
                    {hit.detail && <span className="ml-auto min-w-0 truncate text-13 text-muted-foreground">{hit.detail}</span>}
                  </div>
                );
              })}
            </div>
          ))}
        </div>
        <div role="status" className="px-2 text-13 text-muted-foreground">
          {hits.length === 0 && !isLoading && !error && <p className="py-4 [overflow-wrap:anywhere]">Nothing is called “{text.trim()}”.</p>}
          {notes.map((note) => (
            <p key={note} className="py-2">
              {note}
            </p>
          ))}
        </div>
      </div>
    </>
  );
}

/** Goes to a page, a workload or a cluster by its name. */
export function SearchDialog({ areas, open, onOpenChange }: { areas: NavArea[]; open: boolean; onOpenChange: (open: boolean) => void }) {
  const navigate = useNavigate();
  const went = useRef(false);
  const before = useRef<Element | null>(null);
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className="bottom-auto top-0 flex max-h-[80dvh] flex-col gap-0 overflow-hidden rounded-b-lg rounded-t-none p-0 sm:top-[12vh] sm:max-w-xl sm:translate-y-0"
        onOpenAutoFocus={() => {
          went.current = false;
          before.current = document.activeElement;
        }}
        onCloseAutoFocus={(e) => {
          e.preventDefault();
          // Another page takes the focus itself.
          if (!went.current && before.current instanceof HTMLElement) before.current.focus();
        }}
      >
        <DialogTitle className="sr-only">Search</DialogTitle>
        <DialogDescription className="sr-only">Arrow keys go through the results, Enter opens one.</DialogDescription>
        <SearchBox
          areas={areas}
          onPick={(to) => {
            went.current = true;
            onOpenChange(false);
            void navigate(to);
          }}
        />
      </DialogContent>
    </Dialog>
  );
}
