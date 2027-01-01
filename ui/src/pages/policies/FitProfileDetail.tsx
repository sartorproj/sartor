import { useQuery } from '@tanstack/react-query';
import { useParams } from 'react-router';
import { ApiProblem } from '@/components/ApiProblem';
import { Facts, Page, Panel } from '@/components/Page';
import { Pill } from '@/components/ops';
import { Loading } from '@/components/State';
import { Urgent } from '@/components/Urgent';
import { displayText, pluralCount } from '@/lib/format';
import { fitProfileQuery } from '@/lib/v2/queries';

function formatTimestamp(value: unknown): string {
  if (typeof value !== 'string') return displayText(value);
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? displayText(value) : date.toLocaleString();
}

const RAILS: Array<{ key: 'minCPU' | 'minMemory' | 'maxCPU' | 'maxMemory'; label: string }> = [
  { key: 'minCPU', label: 'Minimum CPU request' },
  { key: 'minMemory', label: 'Minimum memory request' },
  { key: 'maxCPU', label: 'Maximum CPU request' },
  { key: 'maxMemory', label: 'Maximum memory request' },
];

export default function FitProfileDetail() {
  const { cluster, namespace, name } = useParams<{ cluster: string; namespace: string; name: string }>();
  const ref = cluster && namespace && name ? { cluster, namespace, name } : undefined;
  const { data: fitProfile, isLoading, error, refetch } = useQuery(fitProfileQuery(ref));

  const title = fitProfile ? displayText(fitProfile.displayName || fitProfile.name, name) : (name ?? 'Fit Profile');
  const crumbs = [{ label: 'Fit Profiles', to: '/fitprofiles' }];

  if (!fitProfile) {
    return (
      <Page title={title} crumbs={crumbs}>
        {isLoading ? <Loading what="the Fit Profile" /> : <ApiProblem error={error} what="the Fit Profile" missing={`There is no Fit Profile ${name ?? ''}`} onRetry={refetch} />}
      </Page>
    );
  }

  const { validation: check } = fitProfile;
  const valid = check && check.strategyValid && check.parametersValid;
  const rails = RAILS.filter((r) => fitProfile.safetyRails?.[r.key]);
  const parameters = fitProfile.parameters && typeof fitProfile.parameters === 'object' ? Object.entries(fitProfile.parameters) : [];
  const used = fitProfile.workloads > 0 ? `${pluralCount(fitProfile.workloads, 'workload')} ${fitProfile.workloads === 1 ? 'uses' : 'use'} it.` : 'No workload uses it.';

  return (
    <Page title={title} crumbs={crumbs} sentence={valid === false ? `It can't be used as it is. ${used}` : used}>
      {check && !valid && (
        <Urgent tone="bad" title={check.strategyValid ? 'Its parameters are not valid' : 'Its strategy is not valid'}>
          {displayText(check.message, 'The server gives no reason.')}
        </Urgent>
      )}
      {fitProfile.description && <p className="max-w-[75ch] text-muted-foreground [overflow-wrap:anywhere]">{fitProfile.description}</p>}
      <div className="grid grid-cols-1 items-start gap-4 lg:grid-cols-2">
        <Panel title="Fit Profile" flush>
          <Facts
            layout="rows"
            facts={[
              { label: 'Strategy', value: displayText(fitProfile.strategy) },
              { label: 'Checked', value: check ? <Pill tone={valid ? 'good' : 'bad'}>{valid ? 'Valid' : 'Not valid'}</Pill> : 'Not yet', note: check?.checkedAt && formatTimestamp(check.checkedAt) },
              { label: 'Cluster', value: displayText(fitProfile.cluster) },
              { label: 'Namespace', value: displayText(fitProfile.namespace) },
              { label: 'Priority', value: displayText(fitProfile.priority, 'Default') },
              ...(fitProfile.createdAt ? [{ label: 'Created', value: formatTimestamp(fitProfile.createdAt) }] : []),
            ]}
          />
          {check && valid && check.message && <p className="border-t border-border px-4 py-2 text-13 text-muted-foreground [overflow-wrap:anywhere]">{check.message}</p>}
        </Panel>
        {parameters.length > 0 && (
          <Panel title="Parameters of the strategy" flush>
            <Facts
              layout="rows"
              facts={parameters.map(([label, value]) => ({
                label,
                value: <span className="whitespace-pre-wrap font-mono text-13">{typeof value === 'object' && value !== null ? JSON.stringify(value, null, 2) : String(value)}</span>,
              }))}
            />
          </Panel>
        )}
        {rails.length > 0 && (
          <Panel title="Limits" note="for what it recommends" flush>
            <Facts layout="rows" facts={rails.map((r) => ({ label: r.label, value: <span className="font-mono text-13">{fitProfile.safetyRails?.[r.key]}</span> }))} />
          </Panel>
        )}
      </div>
    </Page>
  );
}
