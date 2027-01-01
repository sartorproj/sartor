import { useQuery } from '@tanstack/react-query';
import { Link, useNavigate } from 'react-router';
import { CheckCircle, XCircle, MinusCircle } from 'lucide-react';
import { ErrorNote } from '@/components/AnalyticsNotes';
import { DataTable, type TableColumn } from '@/components/DataTable';
import { Page } from '@/components/Page';
import { Pill } from '@/components/ops';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { displayText, pluralCount } from '@/lib/format';
import { useSelectedClusters, useServer } from '@/lib/server';
import type { Schemas } from '@/lib/v2/client';
import { fitProfilesQuery } from '@/lib/v2/queries';

type FitProfile = Schemas['FitProfile'];

function StatusBadge({ profile }: { profile: FitProfile }) {
  if (!profile.validation)
    return (
      <Pill tone="neutral">
        <MinusCircle />
        Not checked
      </Pill>
    );
  return profile.validation.strategyValid && profile.validation.parametersValid ? (
    <Pill tone="good">
      <CheckCircle />
      Valid
    </Pill>
  ) : (
    <Pill tone="bad">
      <XCircle />
      Invalid
    </Pill>
  );
}

export default function FitProfiles() {
  const navigate = useNavigate();
  const { showClusters } = useServer();
  const [selected] = useSelectedClusters();
  const { data, isLoading, error, refetch } = useQuery(fitProfilesQuery(selected));
  const fitProfiles = data?.items;

  const invalidCount = fitProfiles
    ? fitProfiles.filter((p) => p.validation && (!p.validation.strategyValid || !p.validation.parametersValid)).length
    : 0;
  const sentence = !fitProfiles
    ? undefined
    : fitProfiles.length === 0
      ? 'No Fit Profiles yet.'
      : `${pluralCount(fitProfiles.length, 'Fit Profile')}${invalidCount > 0 ? `, ${invalidCount} invalid` : ''}.`;

  return (
    <Page title="Fit Profiles" sentence={sentence} clusters="switch">
      {isLoading ? (
        <Loading what="the Fit Profiles" />
      ) : !fitProfiles ? (
        <ErrorNote error={error} onRetry={refetch} what="the Fit Profiles" />
      ) : fitProfiles.length === 0 ? (
        <State kind="empty" title="No Fit Profiles yet" action={<Button asChild variant="outline"><Link to="/generator?kind=fitprofile">Write one</Link></Button>}>
          A Fit Profile says how Sartor turns usage into requests. Only a Tailoring needs one; a policy names its strategy itself.
        </State>
      ) : (
        <DataTable
          data={fitProfiles}
          columns={[
              {
                key: 'name',
                label: 'Name',
                sortable: true,
                render: (p) => (
                  <div className="max-w-[18rem] min-w-0">
                    <div className="truncate font-medium" title={displayText(p.displayName || p.name)}>
                      {displayText(p.displayName || p.name)}
                    </div>
                    {p.displayName && p.displayName !== p.name && <div className="truncate font-mono text-xs text-muted-foreground">{p.name}</div>}
                  </div>
                ),
              },
              ...(showClusters
                ? [
                    {
                      key: 'cluster',
                      label: 'Cluster',
                      sortable: true,
                      filterable: true,
                      getFilterValue: (p: FitProfile) => p.cluster,
                      render: (p: FitProfile) => (
                        <span className="block max-w-[12rem] truncate font-mono text-xs text-muted-foreground" title={p.cluster}>
                          {p.cluster}
                        </span>
                      ),
                    },
                  ]
                : []),
              {
                key: 'namespace',
                label: 'Namespace',
                className: 'max-lg:hidden',
                sortable: true,
                filterable: true,
                getFilterValue: (p) => p.namespace,
                render: (p) => <span className="font-mono text-xs text-muted-foreground">{p.namespace}</span>,
              },
              {
                key: 'strategy',
                label: 'Strategy',
                className: 'max-sm:hidden',
                sortable: true,
                filterable: true,
                getFilterValue: (p) => p.strategy,
                render: (p) => <Pill className="font-mono font-normal">{displayText(p.strategy)}</Pill>,
              },
              {
                key: 'description',
                label: 'Description',
                className: 'max-lg:hidden',
                sortable: false,
                render: (p) => (
                  <span className="block max-w-[24rem] truncate text-muted-foreground" title={p.description || undefined}>
                    {displayText(p.description)}
                  </span>
                ),
              },
              {
                key: 'workloads',
                label: 'Used by',
                className: 'max-sm:hidden',
                sortable: true,
                render: (p) => (
                  <span className="whitespace-nowrap font-mono text-xs" title="Workloads that use it, of those this key can see">
                    {pluralCount(p.workloads, 'workload')}
                  </span>
                ),
              },
              {
                key: 'status',
                label: 'Status',
                sortable: true,
                render: (p) => <StatusBadge profile={p} />,
              },
            ] as TableColumn<FitProfile>[]}
            searchPlaceholder="Search fit profiles by name, strategy, description..."
            defaultSort={{ key: 'name', direction: 'asc' }}
            onRowClick={(p) =>
              navigate(`/clusters/${encodeURIComponent(p.cluster)}/namespaces/${encodeURIComponent(p.namespace)}/fit-profiles/${encodeURIComponent(p.name)}`)
            }
          />
      )}
    </Page>
  );
}
