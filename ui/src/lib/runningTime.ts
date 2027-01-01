import { DASH, formatAmount, formatCompactAmount, formatCount } from './format';

const DAY = 86400;

export const isJobKind = (kind: string) => ['CronJob', 'Job', 'ScaledJob'].includes(kind);

/** What a job has instead of a replica count. */
export interface JobTime {
  /**
   * How long all pods of the job together run per day, on average over the
   * analysis window. 0 when no other run is expected; undefined when unknown,
   * for other kinds, and on servers that don't analyze jobs.
   */
  podSecondsPerDay?: number;
}

export const RUNNING_TIME_NOTE =
  'A time per day is how long all pods of a job run together. Savings count only this time, so a large job that runs briefly saves little. It is an average over the analysis window, so it is too low for a job that is newer than the window.';

/** More than 1 when several pods run at once. */
export const averagePods = (podSecondsPerDay: number) => podSecondsPerDay / DAY;

/** The two largest units: "45s", "1m 30s", "12m", "8h 20m", "240h". */
export function formatRunningTime(seconds: number): string {
  if (seconds > 0 && seconds < 1) return '<1s';
  const pair = (value: number, unit: string, per: number, smallUnit: string) => {
    const rest = value % per;
    return `${Math.floor(value / per)}${unit}${rest > 0 ? ` ${rest}${smallUnit}` : ''}`;
  };
  const s = Math.round(seconds);
  if (s < 60) return `${s}s`;
  if (s < 600) return pair(s, 'm', 60, 's');
  const minutes = Math.round(s / 60);
  if (minutes < 60) return `${minutes}m`;
  if (minutes < 6000) return pair(minutes, 'h', 60, 'm');
  return `${formatCompactAmount(minutes / 60)}h`;
}

export function averagePodsText(podSecondsPerDay: number): string {
  if (podSecondsPerDay === 0) return 'Suspended, or no other run is expected, so there is nothing to save';
  return `${formatAmount(averagePods(podSecondsPerDay))} pods on average`;
}

/** The value of a "Replicas" column: the count, or "8h 20m/day" for a job. */
export function replicasOrTime({ kind, replicas, podSecondsPerDay }: JobTime & { kind: string; replicas: number | null }): { text: string; title?: string } {
  if (podSecondsPerDay !== undefined) return { text: `${formatRunningTime(podSecondsPerDay)}/day`, title: averagePodsText(podSecondsPerDay) };
  if (!replicas && isJobKind(kind)) return { text: DASH, title: 'Not known how long its pods run' };
  return { text: formatCount(replicas) };
}
