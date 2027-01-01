import type { Tailoring } from '@/lib/api';
import type { WorkloadRef } from '@/lib/paths';
import { containerSignals, type ContainerSignals } from '@/lib/provisioning';
import { autoscalerContext, containerResources, type AutoscalerContext, type ContainerResources } from '@/lib/tailoringDetail';
import { tailoringOf, workloadRef } from '@/lib/v2/adapters';
import type { Schemas } from '@/lib/v2/client';

/** What all tabs need of a workload that Sartor analyzes. */
export interface WorkloadView {
  target: WorkloadRef;
  workload: Schemas['WorkloadDetail'];
  recommendation: Schemas['Recommendation'];
  /** The same in the form of a Tailoring, which the cards are made for. */
  tailoring: Tailoring;
  analyzed: boolean;
  containers: ContainerResources[];
  ctx: AutoscalerContext;
  signals?: ContainerSignals[];
}

/** Where the FitProfile of the workload is: in the cluster of its Tailoring. Undefined when that has none with this name. */
export const fitProfileRef = (w: Schemas['WorkloadDetail']) =>
  w.fitProfile && w.fitProfileNamespace && w.fitProfileFound !== false ? { cluster: w.tailoring?.cluster || w.cluster, namespace: w.fitProfileNamespace, name: w.fitProfile } : undefined;

/** What applies instead, after the name of the FitProfile. */
export const NO_FIT_PROFILE = 'not in this cluster, so the percentile strategy with its defaults applies';

export function workloadView(workload: Schemas['WorkloadDetail'], recommendation: Schemas['Recommendation'], ownCluster?: string): WorkloadView {
  const tailoring = tailoringOf(workload, recommendation, ownCluster);
  return {
    target: workloadRef(workload),
    workload,
    recommendation,
    tailoring,
    analyzed: !!tailoring.status.lastAnalysis,
    containers: containerResources(tailoring),
    ctx: autoscalerContext(tailoring.status),
    signals: containerSignals(tailoring),
  };
}
