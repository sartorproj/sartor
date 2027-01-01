import { useQuery } from '@tanstack/react-query';
import { ChevronRight } from 'lucide-react';
import { Link } from 'react-router';
import { ApiProblem } from '@/components/ApiProblem';
import { FeatureState, useFeature } from '@/components/FeatureState';
import { Pill } from '@/components/ops';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { groupIntegrations, integrationState, type Row } from '@/lib/integrations';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters } from '@/lib/server';
import { useNow } from '@/lib/useNow';
import { integrationsQuery, settingsQuery } from '@/lib/v2/queries';

function IntegrationRow({ row }: { row: Row }) {
  const [selected] = useSelectedClusters();
  const state = integrationState(row.state);
  return (
    <li className="border-t border-border">
      <Link to={withClusters(row.to, selected)} className="group flex items-center gap-3 px-4 py-2.5 hover:bg-muted/50 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring pointer-coarse:min-h-11">
        <span className="min-w-0 flex-1 [overflow-wrap:anywhere]">
          <span className="font-medium group-hover:underline">{row.name}</span>
          {row.text && <span className="block text-13 text-muted-foreground">{row.text}</span>}
        </span>
        <Pill tone={state.tone}>{state.label}</Pill>
        <ChevronRight aria-hidden className="size-4 shrink-0 text-muted-foreground" />
      </Link>
    </li>
  );
}

const counted = (count: number, text: string) => (count > 0 ? `${count} ${text}` : undefined);

export default function Connections() {
  const now = useNow();
  const enabled = useFeature('integrations');
  const { data, error, refetch } = useQuery({ ...integrationsQuery(), enabled });
  const settings = useQuery({ ...settingsQuery(), enabled });
  const groups = data && groupIntegrations(data.items, settings.data, now);
  const rows = groups?.flatMap((g) => g.rows) ?? [];
  const count = (state: string) => rows.filter((r) => r.state === state).length;
  const sentence = [counted(count('connected'), 'connected'), counted(count('failed'), 'failed'), counted(count('notChecked'), 'not checked yet')].filter(Boolean).join(', ');
  return (
    <Page title="Integrations" sentence={groups && (sentence ? `${sentence}.` : 'None is set up yet.')}>
      {!groups ? (
        <Panel flush>{!enabled ? <FeatureState feature="integrations" what="Integrations" /> : error ? <ApiProblem error={error} what="the integrations" onRetry={refetch} /> : <Loading what="the integrations" />}</Panel>
      ) : (
        <>
          {!!error && (
            <Panel flush>
              <State kind="away" title="These states may be out of date">The server didn&apos;t answer the last request.</State>
            </Panel>
          )}
          <div className="grid grid-cols-[minmax(0,1fr)] items-start gap-4 lg:grid-cols-2">
            {groups.map((group) => (
              <Panel key={group.id} title={group.label} note={group.note} flush>
                <ul>
                  {group.rows.map((row) => (
                    <IntegrationRow key={row.id} row={row} />
                  ))}
                </ul>
              </Panel>
            ))}
          </div>
          {!!settings.error && !settings.data && (
            <Panel flush>
              <State kind="partial" title="Git, Argo CD, Flux and OpenCost are missing here">Their settings could not be loaded.</State>
            </Panel>
          )}
        </>
      )}
    </Page>
  );
}
