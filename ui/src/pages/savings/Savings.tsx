import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Check, Link2 } from 'lucide-react';
import { Link, Navigate, useLocation, useSearchParams } from 'react-router';
import { Banner } from '@/components/Banner';
import { ComingWorkloads } from '@/components/ComingWorkloads';
import { Page } from '@/components/Page';
import { SavingsFilters } from '@/components/analytics/SavingsFilters';
import { useWorkloadExplorer } from '@/components/analytics/useWorkloadExplorer';
import { VerifiedSavings } from '@/components/analytics/VerifiedSavings';
import { MatchingTotals, SavingsPlaces, WorkloadSavings } from '@/components/analytics/WorkloadExplorer';
import { FleetOverview } from '@/components/overview/FleetOverview';
import { Button } from '@/components/ui/button';
import { withParams } from '@/lib/params';
import { useSelectedClusters } from '@/lib/server';
import { useScrollToHash } from '@/lib/useScrollToHash';
import { savingsQuery, verifiedSavingsQuery } from '@/lib/v2/queries';
import { NothingFollowed } from '../workloads/NothingFollowed';
import { possibleSaving } from './amounts';
import { Relation } from './Relation';

function CopyLink() {
  const [copied, setCopied] = useState(false);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(window.location.href);
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    } catch {
      setCopied(false);
    }
  };
  return (
    <Button variant="outline" onClick={copy} title="Copy a link to this view">
      {copied ? <Check aria-hidden /> : <Link2 aria-hidden />}
      <span aria-live="polite">{copied ? 'Copied' : 'Copy link'}</span>
    </Button>
  );
}

const LARGEST = 'cost.netPerMonth';

function SavingsPage() {
  const explorer = useWorkloadExplorer();
  const [params] = useSearchParams();
  const [selected] = useSelectedClusters();
  const possible = useQuery(savingsQuery(selected));
  const verified = useQuery(verifiedSavingsQuery(selected));
  useScrollToHash(explorer.report !== undefined && !possible.isPending && !verified.isPending);

  const open = possible.data && possibleSaving(possible.data);
  const largest = withParams(params, { sort: possible.data?.totals.cost ? LARGEST : 'cpu.netCores', order: 'desc', offset: undefined });
  return (
    <Page
      title="Savings"
      clusters="switch"
      sentence={
        open && possible.data!.tailorings.included > 0 ? (
          <>
            {[open.value, open.unit, open.less ? 'could still be saved' : 'more would be needed'].filter(Boolean).join(' ')}
            {open.but && `, ${open.but}`}.{' '}
            <Link to={{ search: `?${largest}`, hash: '#workloads' }} className="text-primary underline underline-offset-2">
              Largest savings first
            </Link>
          </>
        ) : undefined
      }
      actions={<CopyLink />}
    >
      <ComingWorkloads />
      {explorer.notice && (
        <Banner tone="warn" onDismiss={explorer.dismissNotice}>
          {explorer.notice}
        </Banner>
      )}
      <Relation />
      {possible.data?.tailorings.total === 0 ? (
        <NothingFollowed />
      ) : (
        <>
          <SavingsFilters explorer={explorer} />
          <MatchingTotals explorer={explorer} />
          <SavingsPlaces explorer={explorer} />
          <WorkloadSavings explorer={explorer} />
        </>
      )}
      <FleetOverview />
      <VerifiedSavings query={verified} clusters={selected} />
    </Page>
  );
}

/** Links from when the costs of OpenCost were a part or a tab of this page. */
function costsLink(search: string, hash: string): string | undefined {
  const params = new URLSearchParams(search);
  if (params.get('view')?.trim().toLowerCase() !== 'resources' && hash !== '#resources') return undefined;
  const clusters = new URLSearchParams(params.getAll('cluster').map((c) => ['cluster', c])).toString();
  return `/savings/costs${clusters && `?${clusters}`}#resources`;
}

/** What was saved, what more is possible, where, and how that went over time. */
export default function Savings() {
  const { search, hash } = useLocation();
  const costs = costsLink(search, hash);
  return costs ? <Navigate to={costs} replace /> : <SavingsPage />;
}
