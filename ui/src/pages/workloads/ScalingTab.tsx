import { AutoscalingFitSection, NO_SUGGESTION_NOTE } from '@/components/detail/AutoscalingFitSection';
import { ScalingForecastCard } from '@/components/detail/ScalingForecastCard';
import { ScalingTargetsCard } from '@/components/detail/ScalingTargetsCard';
import { embeddedExplanation, EXPLANATION_NOT_RECORDED } from '@/lib/api';
import { webUrl } from '@/lib/changeHistory';
import { statusChangeLabel } from '@/lib/gitops';
import { scalingTargetsView } from '@/lib/scalingTargets';
import { autoscalingFitModel } from '@/lib/tailoringDetail';
import type { WorkloadView } from './view';

/** There before the first analysis too, because it doesn't need one. */
export function ScalingForecast({ view: { target, workload, tailoring: { status } } }: { view: WorkloadView }) {
  const forecast = workload.autoscaling?.forecast;
  const pullRequest =
    status.prState && ['open', 'merged', 'closed'].includes(status.prState) ? { label: statusChangeLabel(status), url: webUrl(status.prUrl), state: status.prState } : undefined;
  return forecast && <ScalingForecastCard target={target} forecast={forecast} pullRequest={pullRequest} />;
}

/** How the autoscalers and the recommendation work together. */
export function ScalingTab({ view }: { view: WorkloadView }) {
  const { workload, tailoring, containers, ctx } = view;
  const explanation = embeddedExplanation(tailoring);
  const targets = scalingTargetsView(workload, containers);
  const note = explanation ? explanation.containers.length === 0 && explanation.reason : EXPLANATION_NOT_RECORDED;
  return (
    <>
      <AutoscalingFitSection model={autoscalingFitModel(ctx, containers, explanation?.autoscalingFit)} conflicts={ctx.conflicts} shift={ctx.shift} note={note || NO_SUGGESTION_NOTE} />
      {targets && <ScalingTargetsCard view={targets} />}
      <ScalingForecast view={view} />
    </>
  );
}
