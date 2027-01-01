import { formatDistance } from 'date-fns';
import type { ReactNode } from 'react';
import { Panel } from '@/components/Page';
import { CoverageNote } from '@/components/CoverageNote';
import { PricingNote } from '@/components/PricingNote';
import { State } from '@/components/State';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import type { DiscoveryReport } from '@/lib/api';
import { reportWarnings, usageText } from '@/lib/discovery';
import { changeTone, DASH, formatAmount, formatChangePercent, formatCompactAmount, formatCount, TONE_TEXT } from '@/lib/format';
import { formatMoney } from '@/lib/pricing';
import type { Schemas } from '@/lib/v2/client';
import { listed } from '@/lib/words';

export type Scan = Schemas['ClusterDiscovery'];

function ago(time: string | undefined, now: Date): string | undefined {
  const at = new Date(time ?? '');
  return Number.isNaN(at.getTime()) ? undefined : formatDistance(at, now, { addSuffix: true });
}

const code = '[overflow-wrap:anywhere] rounded bg-muted px-1 font-mono text-foreground';

function DiscoveryOff({ reason, clusters }: { reason?: string; /** Named when it is on for others. */ clusters?: string[] }) {
  return (
    <State kind="off" title={clusters ? `Discovery is off for ${listed(clusters)}` : 'Discovery is off'}>
      {reason && <p className="mb-1">{reason}</p>}
      <p>
        Start the Sartor server with <code className={code}>--auto-discover</code> to see what every workload could save before Sartor follows it. When the Atelier sets{' '}
        <code className={code}>prometheus.clusterLabel</code> or, for ClickHouse, <code className={code}>metricsSource.clickhouse.clusterAttribute</code>, also pass this cluster&apos;s value of it with{' '}
        <code className={code}>--auto-discover-cluster</code>. The scan only reads and changes nothing.
      </p>
    </State>
  );
}

/** The clusters without a report, each reason once. */
export function MissingScans({ scans, missing, now }: { scans: Scan[]; /** Why the server has no discovery. */ missing?: string; now: Date }) {
  const names = (state: string) => scans.filter((s) => s.state === state).map((s) => s.cluster);
  const [pending, failed] = [names('pending'), scans.filter((s) => s.state === 'failed')];
  const reasons = [...new Set(scans.filter((s) => s.state === 'off').map((s) => s.message))];
  const other = scans.filter((s) => !['ready', 'off', 'pending', 'failed'].includes(s.state));
  const none = scans.every((s) => s.state === 'off');
  return (
    <>
      {missing ? (
        <DiscoveryOff reason={missing} />
      ) : (
        reasons.map((reason) => {
          const clusters = none && reasons.length === 1 ? undefined : scans.filter((s) => s.state === 'off' && s.message === reason).map((s) => s.cluster);
          // Only one of the reasons goes away with the flag; the others are said by the server alone.
          if (!reason || reason.includes('--auto-discover')) return <DiscoveryOff key="flag" clusters={clusters} />;
          return (
            <State key={reason} kind="off" title={clusters ? `Discovery is off for ${listed(clusters)}` : 'Discovery is off'}>
              {reason}.
            </State>
          );
        })
      )}
      {pending.length > 0 && (
        <State kind="empty" title={`The first scan of ${listed(pending)} is running`}>
          Its workloads are here as soon as it is done. In a large cluster that can take up to an hour.
        </State>
      )}
      {failed.map((s) => (
        <State key={s.cluster} kind="away" title={`There is no report for ${s.cluster}`}>
          {s.message ?? 'The scan failed.'}
          {ago(s.failedAt, now) && ` This was ${ago(s.failedAt, now)}.`} The server tries again by itself.
        </State>
      ))}
      {other.length > 0 && (
        <State kind="away" title={`There is no report for ${listed(other.map((s) => s.cluster))}`}>
          The server says: {other[0].state}.
        </State>
      )}
    </>
  );
}

function Requests({ requested, saved }: { requested: number; saved: number }) {
  const change = requested > 0 ? (-saved / requested) * 100 : null;
  return (
    <>
      <span className="text-muted-foreground">{formatCompactAmount(requested)} → </span>
      {formatCompactAmount(requested - saved)} <span className={TONE_TEXT[changeTone(change)]}>{formatChangePercent(change)}</span>
    </>
  );
}

function Low({ report }: { report: DiscoveryReport }) {
  const { lowConfidence: low } = report.totals;
  if (low.workloads === 0) return 'None';
  const amount = low.cost ? formatMoney(low.cost.reclaimablePerMonth, report.pricing?.currency) : `${formatAmount(low.cpuCores)} cores, ${formatAmount(low.memoryGiB)} GiB`;
  return `${amount} in ${formatCount(low.workloads)}`;
}

/** Which clusters have each text, in the order of the clusters. */
function byText<T>(reports: DiscoveryReport[], of: (report: DiscoveryReport) => T, textOf: (value: T) => string): Array<{ value: T; clusters: string[] }> {
  const found = new Map<string, { value: T; clusters: string[] }>();
  for (const report of reports) {
    const value = of(report);
    const known = found.get(textOf(value));
    if (known) known.clusters.push(report.cluster);
    else found.set(textOf(value), { value, clusters: [report.cluster] });
  }
  return [...found.values()];
}

/** The totals of each scan. They are of all workloads of a cluster, so they are never added to those of the followed ones. */
export function ScanPanel({ reports, scans, now }: { reports: DiscoveryReport[]; scans: Scan[]; now: Date }) {
  const priced = reports.some((r) => r.totals.cost);
  const several = reports.length > 1;
  const usage = byText(reports, usageText, String);
  const pricing = byText(reports, (r) => r.pricing, (p) => JSON.stringify(p ?? null));
  const coverage = byText(reports, (r) => r.coverage, (c) => JSON.stringify(c ?? null)).filter(({ value }) => value);
  const named = (clusters: string[], groups: number): ReactNode => groups > 1 && <span className="font-medium text-foreground">{listed(clusters)}: </span>;
  const notCompared = reports.filter((r) => !r.comparisonWindow && r.totals.analyzed > 0);
  const right = 'whitespace-nowrap text-right tabular-nums';
  return (
    <Panel title="The scans" note="Of every workload in a cluster, also those that Sartor follows. So these numbers include the ones of the other pages." flush className="overflow-hidden">
      {reports.map((report) => {
        const failed = scans.find((s) => s.cluster === report.cluster && s.failedAt);
        const warnings = [...(failed ? [`The last scan failed${ago(failed.failedAt, now) ? ` ${ago(failed.failedAt, now)}` : ''}: ${failed.message ?? 'unknown error.'} These are the numbers of the scan before it.`] : []), ...reportWarnings(report)];
        return (
          warnings.length > 0 && (
            <State key={report.cluster} kind="partial" title={`The scan of ${report.cluster} needs a look`} className="border-b border-border">
              {warnings.map((warning, i) => (
                <p key={i}>{warning}</p>
              ))}
            </State>
          )
        );
      })}
      <Table aria-label="Totals of the scans">
        <TableHeader>
          <TableRow>
            <TableHead>Cluster</TableHead>
            <TableHead className="text-right">Workloads analyzed</TableHead>
            {priced && (
              <TableHead className="text-right" title="What the requests shrink minus what under-provisioned containers need more, without decreases of low confidence">
                Net savings a month
              </TableHead>
            )}
            <TableHead className="text-right">CPU requests, cores</TableHead>
            <TableHead className="text-right">Memory requests, GiB</TableHead>
            <TableHead className="text-right" title="These workloads could shrink too, but their measured usage may not represent them. Sartor doesn't lower them by itself.">
              Low confidence, not counted
            </TableHead>
            <TableHead className="text-right">Under-provisioned</TableHead>
            <TableHead>Scanned</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {reports.map((report) => {
            const { totals, pricing: prices } = report;
            return (
              <TableRow key={report.cluster}>
                <TableCell className="whitespace-nowrap font-medium">{report.cluster}</TableCell>
                <TableCell className={right}>
                  {formatCount(totals.analyzed)} of {formatCount(totals.workloads)}
                  {totals.signalsUnknown > 0 && <div className="text-xs text-warn">signals unknown for {formatCount(totals.signalsUnknown)}</div>}
                </TableCell>
                {priced && (
                  <TableCell className={right}>
                    {totals.cost ? (
                      <>
                        <span className={TONE_TEXT[changeTone(-totals.cost.netPerMonth)]}>{formatMoney(totals.cost.netPerMonth, prices?.currency)}</span>
                        <div className="text-xs text-muted-foreground">
                          {formatMoney(totals.cost.reclaimablePerMonth, prices?.currency)} less, {formatMoney(totals.cost.increasePerMonth, prices?.currency)} more
                        </div>
                      </>
                    ) : (
                      DASH
                    )}
                  </TableCell>
                )}
                <TableCell className={right}>
                  <Requests requested={totals.requestedCpuCores} saved={totals.cpuCores} />
                </TableCell>
                <TableCell className={right}>
                  <Requests requested={totals.requestedMemoryGiB} saved={totals.memoryGiB} />
                </TableCell>
                <TableCell className={right}>
                  <Low report={report} />
                </TableCell>
                <TableCell className={right}>
                  <span className={totals.underProvisioned > 0 ? 'text-warn' : undefined}>{formatCount(totals.underProvisioned)}</span>
                  <div className="text-xs text-muted-foreground">{formatCount(totals.protected)} OOM-killed or throttled</div>
                </TableCell>
                <TableCell className="whitespace-nowrap text-muted-foreground">{ago(report.generatedAt, now) ?? DASH}</TableCell>
              </TableRow>
            );
          })}
        </TableBody>
      </Table>
      <div className="grid gap-1 border-t border-border px-4 py-3 text-xs text-muted-foreground">
        {coverage.map(({ value, clusters }) => (
          <div key={clusters[0]}>
            {named(clusters, reports.length)}
            <CoverageNote coverage={value} />
          </div>
        ))}
        {usage.map(({ value, clusters }) => (
          <p key={value}>
            {named(clusters, usage.length)}
            {value}
          </p>
        ))}
        {notCompared.length > 0 && (
          <p className="text-warn">
            {several && notCompared.length < reports.length && `${listed(notCompared.map((r) => r.cluster))}: `}No workload could be compared with a longer window, so one that was unusually quiet can count as a saving here.
          </p>
        )}
        {pricing.map(({ value, clusters }) => (
          <div key={clusters[0]}>
            {named(clusters, pricing.length)}
            {value ? <PricingNote pricing={value} /> : 'There are no prices, so savings are only shown as CPU and memory.'}
          </div>
        ))}
        <p>
          {priced && 'Savings are the price of the requested CPU and memory; the bill only drops when the freed capacity is removed from the cluster. '}
          Fit profiles and the settings of Tailorings are not used, so the numbers of a workload can differ from those Sartor has once it follows it.
        </p>
      </div>
    </Panel>
  );
}
