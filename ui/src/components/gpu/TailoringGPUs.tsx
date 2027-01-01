import { useQuery } from '@tanstack/react-query';
import { Link } from 'react-router';
import { useServer } from '@/lib/server';
import type { DiscoveryReport, Tailoring } from '@/lib/api';
import { discoveryReport } from '@/lib/v2/adapters';
import { discoveryQuery } from '@/lib/v2/queries';
import { DASH, formatCount } from '@/lib/format';
import { gpuBusy, gpuModels, gpuRecommendationLabel, tailoringGPUs } from '@/lib/gpuReport';
import { formatMoney } from '@/lib/pricing';
import { Section } from '../detail/primitives';
import { Pill, StatStrip, StatTile } from '../ops';
import { GPUDetails } from './GPUDetails';

/** The GPUs of the workload, when the discovery report has it. */
export function GPUCard({ report, tailoring }: { report?: DiscoveryReport; tailoring: Pick<Tailoring, 'metadata' | 'spec'> }) {
  const row = tailoringGPUs(report, tailoring);
  if (!report?.gpu || !row) return null;
  const { workload: w, confidence } = row;
  return (
    <Section
      id="gpus"
      title="GPUs"
      description="From the last scan. Sartor only reports this: it doesn't change GPU requests, and pull requests don't contain them."
      bodyClassName="p-0"
      actions={
        <Link to="/discovery" className="text-xs text-primary hover:underline">
          All GPU workloads
        </Link>
      }
    >
      <StatStrip aria-label="GPUs of this workload">
        <StatTile
          label="GPUs per pod"
          value={w.gpusPerPod === undefined ? <span className="text-warn">unknown</span> : formatCount(w.gpusPerPod)}
          detail={gpuModels(w) ?? 'model unknown'}
        />
        <StatTile label="Busy" title="Share of the time in which the GPUs were at least 5% active" value={gpuBusy(w) ?? <span className="text-warn">unknown</span>} detail="of the time" />
        <StatTile
          className="min-w-[15rem]"
          label="Recommendation"
          value={<span className="font-sans text-base">{gpuRecommendationLabel(w.recommendation)}</span>}
          detail={
            confidence && (
              <Pill tone={confidence.tone} className="font-sans">
                {confidence.label} confidence {confidence.score}
              </Pill>
            )
          }
        />
        <StatTile
          label="Saved / month"
          value={
            row.saving === 'money' ? (
              <span className={row.notCounted ? 'text-muted-foreground' : 'text-good'}>{formatMoney(w.perMonth, w.currency)}</span>
            ) : row.saving === 'unknown' ? (
              <span className="text-warn">unknown</span>
            ) : row.saving === 'noPrice' || row.saving === 'seeNodes' ? (
              <span className="text-warn">{row.saving === 'noPrice' ? 'no price' : 'see nodes'}</span>
            ) : (
              DASH
            )
          }
          detail={<span className="whitespace-normal font-sans">{w.gpuHoursPerMonth > 0 ? `${formatCount(w.gpuHoursPerMonth)} GPU hours become free` : row.saving === 'money' ? 'once its node changes' : 'only when a node goes or gets smaller'}</span>}
        />
      </StatStrip>
      <GPUDetails row={row} report={report.gpu} className="p-5" />
    </Section>
  );
}

/** Loads the scan of the cluster on its own, so a server without discovery changes nothing on the page. */
export function TailoringGPUs({ tailoring }: { tailoring: Tailoring }) {
  const { info } = useServer();
  const cluster = tailoring.spec.target.cluster || info?.cluster || '';
  const { data } = useQuery({ ...discoveryQuery(cluster ? [cluster] : []), enabled: !!cluster, staleTime: 5 * 60_000 });
  const scan = data?.items.find((item) => item.cluster === cluster);
  const report = scan?.state === 'ready' ? discoveryReport(scan) : undefined;
  return <GPUCard report={report} tailoring={tailoring} />;
}
