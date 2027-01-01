import { Link } from 'react-router';
import { Pill } from '@/components/ops';
import { distance } from '@/lib/alerts';
import { changedFields, changeEvent, endOf, fieldName, fieldText, freightText, objectText, promotionPhase, targetText, type ClusterChange, type Promotion, type RecorderGap, gapText } from '@/lib/recorded';
import { eventTime } from '@/lib/timeline';
import type { Schemas } from '@/lib/v2/client';

const row = 'grid grid-cols-[minmax(0,1fr)] gap-x-4 gap-y-1 border-t border-border px-4 py-2.5 sm:grid-cols-[8.5rem_minmax(0,1fr)]';

/** When it was, and how far from the start of an alert if there is one. */
function When({ time, start }: { time: string; start?: number }) {
  const at = Date.parse(time);
  return (
    <div className="text-13 text-muted-foreground">
      {start !== undefined && <div className="font-medium text-foreground">{distance(at, start)}</div>}
      <time dateTime={time} className="tabular-nums">{eventTime(at)}</time>
    </div>
  );
}

const Quiet = ({ children }: { children: React.ReactNode }) => <p className="text-13 text-muted-foreground">{children}</p>;

/** A change in a cluster: what was changed, from what to what, and by which program. */
export function ClusterChangeRow({ change, start, mark }: { change: ClusterChange; start?: number; mark?: string }) {
  const fields = endOf(change) ? [] : changedFields(change);
  const { object, manager, message, backfilled } = change;
  return (
    <li className={row}>
      <When time={change.at} start={start} />
      <div className="min-w-0 [overflow-wrap:anywhere]">
        <p className="font-medium">{changeEvent(change).label} {mark && <Pill tone="info">{mark}</Pill>}</p>
        <Quiet>{[objectText(object), manager && `by ${manager}`].filter(Boolean).join(', ')}</Quiet>
        {message && <p className="mt-1">{message}</p>}
        {fields.length > 0 && (
          <ul className="mt-1 grid gap-0.5 text-13">
            {fields.map((f) => (
              <li key={f.path} title={f.path}>
                <span className="font-mono">{fieldName(f.path)}</span> <span className="text-muted-foreground">{fieldText(f)}</span>
              </li>
            ))}
          </ul>
        )}
        {backfilled && <Quiet>Nobody was watching then. Only the result is known.</Quiet>}
      </div>
    </li>
  );
}

export function PromotionRow({ promotion: p, start }: { promotion: Promotion; start?: number }) {
  const phase = promotionPhase(p.phase);
  return (
    <li className={row}>
      <When time={p.startedAt ?? p.createdAt} start={start} />
      <div className="min-w-0 [overflow-wrap:anywhere]">
        <p className="font-medium">
          {freightText(p.freight) ?? 'Promotion'} to {p.stage} <Pill tone={phase.tone}>{phase.label}</Pill>
        </p>
        <Quiet>Kargo project {p.project}</Quiet>
        {p.message && <p className="mt-1">{p.message}</p>}
        {p.incomplete && <Quiet>Some workloads or details may be missing.</Quiet>}
      </div>
    </li>
  );
}

export function SartorChangeRow({ change, start }: { change: Schemas['Change']; start?: number }) {
  return (
    <li className={row}>
      <When time={change.rolledOutAt ?? change.mergedAt ?? change.createdAt} start={start} />
      <div className="min-w-0 [overflow-wrap:anywhere]">
        <Link to={`/changes/${encodeURIComponent(change.id)}`} className="font-medium text-primary hover:underline">
          {change.rolledOutAt ? 'Sartor’s change rolled out' : change.mergedAt ? 'Sartor’s change merged' : 'Sartor opened a change'}
          {change.number !== undefined && `, #${change.number}`}
        </Link>
      </div>
    </li>
  );
}

/** A time in which changes can be missing. It stands among the changes, so that nobody takes the silence for "nothing changed". */
export function GapRow({ gap }: { gap: RecorderGap }) {
  const [from, to] = [gap.from, gap.to].map((t) => t && eventTime(Date.parse(t)));
  return (
    <li className={`${row} bg-muted/50`}>
      <div className="text-13 tabular-nums text-muted-foreground">{from ? (to ? `${from} to ${to}` : `Since ${from}`) : to ? `Until ${to}` : 'All the time'}</div>
      <div className="min-w-0">
        <p className="font-medium">Not recorded</p>
        <Quiet>{gapText(gap)}</Quiet>
      </div>
    </li>
  );
}

/** Stages that bring new versions to a workload, and the files in Git they write. */
export function StageRow({ stage }: { stage: Schemas['PromotionStage'] }) {
  const running = stage.currentPromotion;
  const last = stage.lastPromotion;
  return (
    <li className="border-t border-border px-4 py-2.5 [overflow-wrap:anywhere]">
      <p className="font-medium">
        {stage.project}, {stage.name} {stage.health && <Pill tone={stage.health === 'Healthy' ? 'good' : stage.health === 'Unhealthy' ? 'bad' : 'neutral'}>{stage.health}</Pill>}
      </p>
      <Quiet>
        {[`Has ${freightText(stage.freight) ?? 'nothing yet'}`, running && `now gets ${freightText(running.freight) ?? 'a new version'}`, last && `last promotion ${promotionPhase(last.phase).label}`].filter(Boolean).join(', ')}
      </Quiet>
      {!!stage.writesTo?.length && (
        <Quiet>
          Writes to {stage.writesTo.map(targetText).join('; ')}. What Sartor changes there can be overwritten by the next promotion.
        </Quiet>
      )}
      {stage.incomplete && <Quiet>Some workloads or details may be missing.</Quiet>}
    </li>
  );
}
