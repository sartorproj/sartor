import { useQueries, useQuery } from '@tanstack/react-query';
import { CalculationCard } from '@/components/detail/CalculationCard';
import { ConfidenceCard } from '@/components/detail/ConfidenceCard';
import { ProfileRecommendationCard } from '@/components/detail/ProfileRecommendationCard';
import { RecommendationCard } from '@/components/detail/RecommendationCard';
import { SafetySignalsCard } from '@/components/detail/SafetySignalsCard';
import { SummaryCard } from '@/components/detail/SummaryCard';
import { usageQueryOptions } from '@/components/detail/usageQueries';
import { TailoringGPUs } from '@/components/gpu/TailoringGPUs';
import { embeddedExplanation, EXPLANATION_NOT_RECORDED, type UsagePoint } from '@/lib/api';
import { confidenceWarning, recommendationConfidence } from '@/lib/confidence';
import { profileRecommendation } from '@/lib/profileRecommendation';
import { safetyWarnings, withProvisioning } from '@/lib/provisioning';
import { statusWarnings } from '@/lib/statusWarnings';
import { countedPods, hasHorizontalScaler, recommendationGroups, savingEstimate, summaryTiles, summaryWarnings, verdict, workloadTotals, type ObservedUsage } from '@/lib/tailoringDetail';
import { median, peak, pointsFor, projectPods, supportsAggregation } from '@/lib/usageSeries';
import { fitProfile as toFitProfile } from '@/lib/v2/adapters';
import { fitProfileQuery } from '@/lib/v2/queries';
import { absentState, isAbsent, STATE_LABELS } from '@/lib/workloadState';
import { fitProfileRef, type WorkloadView } from './view';

/** The summary warnings read the CPU series of at most this many containers, the largest first. */
const OBSERVED_CONTAINERS = 6;

const rangeOf = (points: UsagePoint[]) =>
  points.length > 0 ? { lo: Math.min(...points.map((p) => p.value)), hi: Math.max(...points.map((p) => p.value)) } : undefined;

/** What the workload requests, what it needs, and how Sartor knows. */
export function SizingTab({ view }: { view: WorkloadView }) {
  const { target, workload, recommendation, tailoring, containers, ctx, signals } = view;
  const absent = isAbsent(workload) ? absentState(workload).id : undefined;
  const noProfile = workload.fitProfileFound === false;
  const fitProfileName = noProfile ? undefined : workload.fitProfile;
  const { data: fitProfile } = useQuery({ ...fitProfileQuery(fitProfileRef(workload)), select: toFitProfile, retry: false });

  const observedNames = [...containers]
    .sort((a, b) => (b.current.cpuRequest ?? b.recommended.cpuRequest ?? 0) - (a.current.cpuRequest ?? a.recommended.cpuRequest ?? 0))
    .slice(0, OBSERVED_CONTAINERS)
    .map((c) => c.name);
  const maxQueries = useQueries({ queries: observedNames.map((c) => usageQueryOptions(target, c, 'cpu', 'max')) });
  const avgQueries = useQueries({
    queries: observedNames.map((c, i) => ({ ...usageQueryOptions(target, c, 'cpu', 'avg'), enabled: supportsAggregation(maxQueries[i]?.data) })),
  });
  const observed = new Map<string, ObservedUsage>();
  observedNames.forEach((c, i) => {
    const max = pointsFor(maxQueries[i]?.data, 'max');
    const avg = pointsFor(avgQueries[i]?.data, 'avg');
    observed.set(c, {
      maxCpu: peak(max)?.value,
      busiestMedianCpu: median(max.map((p) => p.value)),
      averageMedianCpu: median(avg.map((p) => p.value)),
    });
  });

  const hpa = ctx.horizontal.find((h) => h.targets.some((t) => t.resource === 'cpu' && t.percent !== undefined));
  const projected =
    containers.length === 1 && hpa && observedNames.length === 1
      ? rangeOf(
          projectPods({
            avg: pointsFor(avgQueries[0]?.data, 'avg'),
            pods: maxQueries[0]?.data?.podCount ?? [],
            request: containers[0].recommended.cpuRequest,
            targetPercent: hpa.targets.find((t) => t.resource === 'cpu')?.percent,
            min: hpa.min,
            max: hpa.max,
          }),
        )
      : undefined;

  const explanation = embeddedExplanation(tailoring) ?? { containers: [], reason: EXPLANATION_NOT_RECORDED };
  const profile = profileRecommendation(tailoring, fitProfile);
  const policyStrategy = workload.tailoring && !noProfile ? undefined : (workload.strategy ?? recommendation.strategy ?? (noProfile ? 'percentile' : undefined));
  const groups = recommendationGroups({ containers, explanation, ctx, fitProfile, fitProfileName, strategy: policyStrategy });
  const counted = countedPods(ctx);
  const confidence = recommendationConfidence(tailoring);
  const warnings = [...statusWarnings(tailoring), ...safetyWarnings(signals), ...confidenceWarning(confidence), ...summaryWarnings(containers, observed)];
  const shortage = tailoring.status.conditions?.find((c) => c.type === 'UnderProvisioned' && c.status === 'True')?.message;
  const limitWarnings = new Set(
    containers
      .filter((c) => {
        const max = observed.get(c.name)?.maxCpu;
        return c.recommended.cpuLimit !== undefined && max !== undefined && c.recommended.cpuLimit < max;
      })
      .map((c) => c.name),
  );

  const found = withProvisioning(verdict(containers, ctx), tailoring);

  return (
    <>
      <SummaryCard verdict={absent ? { badge: { label: STATE_LABELS[absent], tone: absent === 'noPods' ? 'neutral' : 'warn' }, headline: `This is what Sartor recommended while the workload ${absent === 'noPods' ? 'had pods' : 'was there'}`, why: '', scope: found.scope } : found} tiles={summaryTiles(containers, ctx, projected)} saving={absent ? undefined : savingEstimate(containers, ctx)} warnings={warnings} />
      <TailoringGPUs tailoring={tailoring} />
      {confidence && <ConfidenceCard view={confidence} />}
      {signals && <SafetySignalsCard signals={signals} evidence={shortage} />}
      {profile && <ProfileRecommendationCard view={profile} />}
      <div className="grid grid-cols-1 items-start gap-4 xl:grid-cols-2">
        <RecommendationCard groups={groups} totals={workloadTotals(containers, counted?.pods)} totalsAt={counted?.at} limitWarnings={limitWarnings} vpa={ctx.scaling?.vpa ?? []} />
        <CalculationCard containers={containers.map((c) => c.name)} explanation={explanation} hideAveragePerPod={!hasHorizontalScaler(ctx)} />
      </div>
    </>
  );
}
