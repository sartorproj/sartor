import { RUNNING_TIME_NOTE, type JobTime } from '@/lib/runningTime';

/** Explains the times in the "Replicas" column of a table; nothing when it has none. */
export function RunningTimeNote({ rows, className }: { rows: readonly JobTime[]; className?: string }) {
  if (!rows.some((r) => r.podSecondsPerDay !== undefined)) return null;
  return <p className={className}>{RUNNING_TIME_NOTE}</p>;
}
