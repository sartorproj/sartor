import { useState } from 'react';
import { Bell, Boxes, CircleAlert, GitPullRequest, Network, Plug, UserCheck, Users, type LucideIcon } from 'lucide-react';
import { Link } from 'react-router';
import { Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { formatCount } from '@/lib/format';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters } from '@/lib/server';
import { cn } from '@/lib/utils';
import { listed } from '@/lib/words';
import type { Attention } from './useAttention';

const SHOWN = 6;

const ICONS: Record<string, LucideIcon> = { alerts: Bell, connections: Plug, clusters: Network, workloads: Boxes, regressions: GitPullRequest, 'approvals-waiting': UserCheck, groups: Users };

/** What needs a person, each with the one thing to do next. */
export function AttentionList({ attention }: { attention: Attention }) {
  const [all, setAll] = useState(false);
  const [selected] = useSelectedClusters();
  const { items, failed, loading } = attention;
  if (items.length === 0 && failed.length === 0 && !loading) return null;
  const shown = all ? items : items.slice(0, SHOWN);
  const rest = items.length - shown.length;
  return (
    <Panel title="Needs attention" flush>
      {shown.length > 0 && (
        <ul>
          {shown.map(({ source, id, title, text, tone, action }, i) => {
            const Icon = ICONS[source.id] ?? CircleAlert;
            return (
              <li key={`${source.id}/${id}`} className="flex items-start gap-3 border-t border-border px-4 py-3">
                <span className={cn('grid size-8 shrink-0 place-items-center rounded-md', tone === 'bad' ? 'bg-bad/10 text-bad' : 'bg-warn/10 text-warn')}>
                  <Icon aria-hidden className="size-4" />
                </span>
                <div className="flex min-w-0 flex-1 flex-col items-start gap-x-6 gap-y-2.5 sm:flex-row sm:items-center sm:justify-between">
                  <div className="min-w-0 [overflow-wrap:anywhere]">
                    <h3 className="font-semibold">
                      {tone === 'bad' && <span className="sr-only">Serious: </span>}
                      {title}
                    </h3>
                    <p className="line-clamp-3 max-w-[90ch] text-muted-foreground">{text}</p>
                  </div>
                  <Button asChild variant={i === 0 ? 'default' : 'outline'} className="shrink-0">
                    <Link to={withClusters(action.to, selected)} aria-label={`${action.label}: ${title}`}>
                      {action.label}
                    </Link>
                  </Button>
                </div>
              </li>
            );
          })}
        </ul>
      )}
      {(rest > 0 || all) && items.length > SHOWN && (
        <div className="border-t border-border px-4 py-2">
          <Button variant="ghost" aria-expanded={all} onClick={() => setAll(!all)}>
            {all ? 'Show fewer' : `Show ${formatCount(rest)} more`}
          </Button>
        </div>
      )}
      {loading && <Loading what="what needs attention" rows={items.length > 0 ? 1 : 3} />}
      {failed.length > 0 && (
        <State
          kind="partial"
          title={`Sartor couldn't check ${listed(failed, 9)}`}
          className="border-t border-border"
          action={
            <Button variant="outline" onClick={attention.retry}>
              Check again
            </Button>
          }
        >
          There can be more to look at than what is here.
        </State>
      )}
    </Panel>
  );
}
