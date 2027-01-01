import type { Tailoring } from './api';
import { WARNING_REASONS } from './analytics';
import { normalizeConditions } from './scaling';
import type { SummaryWarning } from './tailoringDetail';

const FAILURES: Record<string, string> = {
  TargetFound: 'Target workload not found',
  Analyzed: 'The last analysis failed',
  Ready: 'Not ready',
};

/** What the cluster or the metrics say instead of that the workload is gone. */
const ABSENT: Record<string, string> = {
  TargetHasNoPods: 'The workload has no pods',
  TargetNotReported: "The metrics don't have the workload",
};

/** The Ready message when there is nothing to add. */
const CALCULATED = 'Recommendations calculated';

/**
 * What the conditions say went wrong, with the server's message: a failure, an
 * analysis that did not use a setting, or changes that are not written to Git.
 * Conditions with a place of their own on the page are left out, and so is a
 * Ready condition that repeats another failure. What it repeats of the warning
 * about the pull request is left out too: that is next to the pull request.
 */
export function statusWarnings(tailoring: Pick<Tailoring, 'status'>): SummaryWarning[] {
  const { prWarning } = tailoring.status;
  const conditions = normalizeConditions(tailoring.status.conditions).map((c) => (c.type === 'Ready' && prWarning && c.message?.includes(prWarning) ? { ...c, message: c.message.replace(prWarning, () => '').replace(/[\s.]+$/, '') } : c));
  const targets = conditions.find((c) => c.type === 'AutoscalerNotUpdated' && c.status === 'True');
  const notLive: SummaryWarning[] = targets
    ? [{ key: 'condition-AutoscalerNotUpdated', title: 'Only the requests of the last change are live', detail: targets.message ? `: ${targets.message}` : '', severe: false }]
    : [];
  const failures = Object.keys(FAILURES).flatMap((type) => {
    const c = conditions.find((x) => x.type === type);
    if (!c) return [];
    const reason = c.reason ?? '';
    const warning = (title: string, severe: boolean): SummaryWarning => ({
      key: `condition-${type}`,
      title: reason && reason !== 'Ready' ? `${title} (${reason})` : title,
      detail: c.message ? `: ${c.message}` : '',
      severe,
      raw: severe || type === 'Analyzed',
    });
    if (c.status === 'False') {
      const repeated = type === 'Ready' && conditions.some((x) => x.type !== type && x.type in FAILURES && x.status === 'False' && x.reason === c.reason && x.message === c.message);
      return repeated ? [] : [warning(type === 'TargetFound' && Object.hasOwn(ABSENT, reason) ? ABSENT[reason] : FAILURES[type], true)];
    }
    if (c.status !== 'True') return [];
    if (type === 'Analyzed' && WARNING_REASONS.has(reason)) return [warning('Analysis warning', false)];
    const notWritten = reason === 'Ignored' || reason === 'WriteBackSkipped' || (reason === 'Ready' && c.message?.startsWith(CALCULATED) && c.message !== CALCULATED);
    return type === 'Ready' && notWritten ? [warning('Git write-back', false)] : [];
  });
  return [...failures, ...notLive];
}
