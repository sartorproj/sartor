import type { ReactNode } from 'react';
import type { GPUReport } from '@/lib/api';
import { formatCount, pluralCount } from '@/lib/format';
import { formatGPUHours, gpuEfficiency, gpuLowConfidence, gpuSavings, gpuWarnings, type GPUSavingsView } from '@/lib/gpuReport';
import { Section, WarningList } from '../detail/primitives';
import { StatStrip, StatTile } from '../ops';

const Unit = ({ children }: { children: ReactNode }) => <span className="ml-1 font-sans text-xs text-muted-foreground">{children}</span>;
const Wrapped = ({ children }: { children: ReactNode }) => <span className="whitespace-normal font-sans">{children}</span>;

const NO_AMOUNT: Record<Exclude<GPUSavingsView['state'], 'amount'>, ReactNode> = {
  noPrice: <span className="text-warn">No price</span>,
  unknown: <span className="text-warn">Unknown</span>,
  none: 'None',
};

/** Money and GPU time that becomes free, side by side and never added up. */
export function GPUSummary({ report, cluster, comparable }: { report: GPUReport; /** The one the rest of the page is about. */ cluster: string; /** The page also has savings of CPU and memory in money. */ comparable: boolean }) {
  const savings = gpuSavings(report);
  const efficiency = gpuEfficiency(report);
  const low = gpuLowConfidence(report);
  const { workloads, clusters } = report;
  const several = clusters.length > 1;
  const hasMoney = report.amounts.some((a) => a.perMonth > 0 || a.lowConfidencePerMonth > 0);
  return (
    <Section
      id="discovery-gpus"
      title="GPUs"
      description={several ? `Of all ${formatCount(clusters.length)} clusters in the metrics. CPU and memory on this page are only those of ${cluster || 'one cluster'}.` : 'Sartor only reports this and changes no GPU request, node or node pool.'}
      bodyClassName="p-0"
    >
      {workloads.length > 0 && (
        <StatStrip aria-label="GPU totals">
          <StatTile
            className="min-w-[17rem]"
            label="GPU savings"
            title="The price of whole nodes that can be removed, or the difference to the smaller ones that replace them"
            value={
              savings.state === 'amount' ? (
                <span className="text-good">
                  {savings.amounts.join(' + ')}
                  <Unit>/ month</Unit>
                </span>
              ) : (
                NO_AMOUNT[savings.state]
              )
            }
            detail={<Wrapped>{savings.detail}</Wrapped>}
          />
          <StatTile
            className="min-w-[17rem]"
            label="Efficiency gain"
            title="GPU time that becomes free without a saving in money. It makes room for other work."
            value={
              efficiency.state === 'hours' ? (
                <>
                  {formatGPUHours(report.gpuHoursPerMonth)}
                  <Unit>/ month</Unit>
                </>
              ) : (
                NO_AMOUNT[efficiency.state]
              )
            }
            detail={<Wrapped>{efficiency.detail}</Wrapped>}
          />
          <StatTile
            label="Low confidence"
            title="What recommendations with a low confidence would add"
            value={
              low.length === 0 ? (
                'None'
              ) : (
                <>
                  {low.join(' + ')}
                  <Unit>/ month</Unit>
                </>
              )
            }
            detail={<Wrapped>{low.length === 0 ? 'nothing is left out for it' : 'more, not counted'}</Wrapped>}
          />
          <StatTile label="GPU workloads" value={formatCount(workloads.length)} detail={several ? `in ${pluralCount(clusters.length, 'cluster')}` : undefined} />
        </StatStrip>
      )}
      <div className="space-y-2 px-5 py-3 text-xs text-muted-foreground empty:hidden">
        {hasMoney && (
          <p className="max-w-[70rem]">
            The amounts are list or configured prices of whole nodes, with their CPU and memory{comparable && ", so don't add them to the net savings above"}. Before you remove a node, check the
            minimum size of its pool, PodDisruptionBudgets, local storage, node selectors and volume zones: Sartor can&apos;t see them.
          </p>
        )}
        <WarningList warnings={gpuWarnings(report)} />
      </div>
    </Section>
  );
}
