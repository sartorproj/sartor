import { Fragment, type ReactNode } from 'react';
import type { GPURecommendation, GPUReport, GPUUsage } from '@/lib/api';
import { formatCount } from '@/lib/format';
import { gpuConfidence, gpuEffect, gpuRecommendationLabel, gpuShare, type GPURow } from '@/lib/gpuReport';
import { formatResource, memoryUnitFor } from '@/lib/resourceUnits';
import { cn } from '@/lib/utils';
import { Eyebrow } from '../ops';

function Block({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div className="min-w-0">
      <h3>
        <Eyebrow className="mb-1.5">{title}</Eyebrow>
      </h3>
      {children}
    </div>
  );
}

function Lines({ lines }: { lines: string[] }) {
  return lines.map((line, i) => (
    <p key={i} className="mt-1 text-muted-foreground [overflow-wrap:anywhere]">
      {line}
    </p>
  ));
}

function usageValues(u: GPUUsage, gpusPerPod: number | undefined): Array<[string, string | undefined]> {
  const unit = memoryUnitFor(u.memoryPeakBytes, u.memoryTotalBytes);
  const memory = (bytes: number) => formatResource('memory', bytes, unit);
  const since = new Date(u.first ?? '');
  return [
    ['Busy', gpuShare(u.busyShare)],
    ['Busy in the longer window', gpuShare(u.longerBusyShare)],
    ['P99 activity', gpuShare(u.activityP99)],
    ['Memory peak', u.memoryPeakBytes === undefined ? undefined : `${memory(u.memoryPeakBytes)}${u.memoryTotalBytes === undefined ? '' : ` of ${memory(u.memoryTotalBytes)}`}`],
    ['Used at once per pod', u.usedPerPod === undefined || gpusPerPod === undefined ? undefined : `${formatCount(u.usedPerPod)} of ${formatCount(gpusPerPod)}`],
    ['MIG', u.migProfiles.join(', ') || undefined],
    ['Time with metrics', gpuShare(u.coverage)],
    ['Measured since', Number.isNaN(since.getTime()) ? undefined : since.toLocaleDateString(undefined, { month: 'short', day: 'numeric' })],
  ];
}

function Usage({ usage, gpusPerPod }: { usage: GPUUsage; gpusPerPod?: number }) {
  return (
    <>
      <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-0.5">
        {usageValues(usage, gpusPerPod).map(
          ([label, value]) =>
            value !== undefined && (
              <Fragment key={label}>
                <dt className="text-muted-foreground">{label}</dt>
                <dd className="font-mono tabular-nums">{value}</dd>
              </Fragment>
            ),
        )}
      </dl>
      <Lines
        lines={[
          'Busy is the share of the time in which a GPU was at least 5% active.',
          ...(usage.shared ? ['It shares its GPUs, so part of this use can be that of other pods.'] : []),
          ...(usage.engineMetric ? [] : ['Measured with the coarser GPU utilization, because the exporter does not report the engine activity.']),
        ]}
      />
    </>
  );
}

function Alternative({ alternative, known }: { alternative: GPURecommendation; known: string[] }) {
  const confidence = gpuConfidence(alternative);
  return (
    <li>
      <span className="font-medium text-foreground">{gpuRecommendationLabel(alternative)}</span>
      {confidence && <span className={confidence.held ? 'text-warn' : 'text-muted-foreground'}> · {confidence.label.toLowerCase()} confidence</span>}
      <Lines lines={[alternative.message, ...alternative.notes.filter((n) => !known.includes(n))].filter(Boolean)} />
    </li>
  );
}

/** Why a workload has its recommendation, what it was measured at and what has to happen before the bill is lower. */
export function GPUDetails({ row, report, className }: { row: GPURow; report: GPUReport; className?: string }) {
  const { workload: w, confidence } = row;
  const { recommendation: r } = w;
  const effect = gpuEffect(row, report);
  return (
    <div className={cn('grid gap-x-8 gap-y-4 text-13 lg:grid-cols-2', className)}>
      <div className="min-w-0 space-y-4">
        <Block title="Recommendation">
          <p className="text-foreground [overflow-wrap:anywhere]">{r.message || gpuRecommendationLabel(r)}</p>
          <Lines lines={r.notes} />
        </Block>
        {effect && (
          <Block title="Effect">
            <p className="[overflow-wrap:anywhere]">{effect}</p>
            {row.notCounted && <p className="mt-1 text-warn">Not part of the totals, because the confidence is low.</p>}
            {w.together.length > 0 && w.perMonth !== undefined && (
              <p className="mt-1 text-muted-foreground [overflow-wrap:anywhere]">
                The amount needs the changes of these workloads too: {w.together.map((t) => `${t.namespace}/${t.name} (${t.kind})`).join(', ')}.
              </p>
            )}
          </Block>
        )}
        {r.alternatives.length > 0 && (
          <Block title="Instead of it">
            <ul className="space-y-2">
              {r.alternatives.map((a, i) => (
                <Alternative key={i} alternative={a} known={r.notes} />
              ))}
            </ul>
          </Block>
        )}
      </div>
      <div className="min-w-0 space-y-4">
        <Block title="Measured use">{w.usage ? <Usage usage={w.usage} gpusPerPod={w.gpusPerPod} /> : <p className="text-warn">There are no GPU metrics for it.</p>}</Block>
        {confidence && (
          <Block title={`Confidence ${confidence.score} of 100`}>
            {confidence.reasons.length === 0 ? (
              <p className="text-muted-foreground">Nothing lowered the score.</p>
            ) : (
              <ul className="space-y-1 text-muted-foreground">
                {confidence.reasons.map((reason, i) => (
                  <li key={i} className="[overflow-wrap:anywhere]">
                    {reason.title && <span className="font-medium text-foreground">{reason.title}</span>}
                    {reason.impact !== undefined && <span className="font-mono text-muted-foreground"> −{reason.impact}</span>}
                    {reason.message && ` ${reason.message}`}
                  </li>
                ))}
              </ul>
            )}
          </Block>
        )}
      </div>
    </div>
  );
}
