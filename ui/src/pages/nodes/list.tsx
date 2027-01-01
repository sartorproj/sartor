import { useState, type ReactNode } from 'react';
import { errorMessage } from '@/components/detail/usageQueries';
import { Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { isFinal } from '@/lib/v2/client';
import type { PagedQuery } from './filters';

/** Asks the server, so it applies when the reader is done with typing. */
export function SearchField({ label, value, onChange }: { label: string; value: string; onChange: (value: string) => void }) {
  const [typed, setTyped] = useState(value);
  const apply = () => typed.trim() !== value && onChange(typed.trim());
  return (
    <form
      className="w-full sm:w-64"
      onSubmit={(e) => {
        e.preventDefault();
        apply();
      }}
    >
      <Input type="search" aria-label={label} placeholder={`${label}, then Enter`} value={typed} onChange={(e) => setTyped(e.target.value)} onBlur={apply} />
    </form>
  );
}

export function Paged({ query, noun, rows, empty, children }: { query: PagedQuery; noun: string; rows?: number; empty: ReactNode; children: ReactNode }) {
  const { error } = query;
  const failed = !!error && (
    <Panel flush>
      <State kind="away" title={rows === undefined ? `The ${noun}s can't be loaded` : `The latest ${noun}s can't be loaded`} action={!isFinal(error) && <Button onClick={() => query.refetch()}>Try again</Button>}>
        {errorMessage(error)}
      </State>
    </Panel>
  );
  if (rows === undefined) {
    return (
      failed || (
        <Panel flush>
          <Loading what={`the ${noun}s`} />
        </Panel>
      )
    );
  }
  return (
    <>
      {failed}
      {rows === 0 ? empty : children}
      {query.hasNextPage && (
        <div>
          <Button variant="outline" disabled={query.isFetchingNextPage} onClick={() => query.fetchNextPage()}>
            {query.isFetchingNextPage ? 'Loading…' : `Load more ${noun}s`}
          </Button>
        </div>
      )}
    </>
  );
}
