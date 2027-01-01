import { AlertTriangle } from 'lucide-react';
import { actorText } from '@/lib/changePhase';
import type { Difference } from '@/lib/policies';
import type { Schemas } from '@/lib/v2/client';
import { Button } from '../ui/button';

interface Props {
  /** "policy" or "override" */
  what: string;
  /** How it is now; undefined when it was deleted. */
  current?: { updatedAt: string; updatedBy?: Schemas['AuditActor'] };
  /** What the other one changed. */
  changes: Difference[];
  /** Goes on with the values of the form. */
  onKeep: () => void;
  /** Throws the values of the form away. */
  onDiscard: () => void;
}

/** Said instead of overwriting what somebody else did since the form was opened. */
export function ChangedMeanwhile({ what, current, changes, onKeep, onDiscard }: Props) {
  return (
    <div role="alert" className="rounded-lg border border-warn bg-panel px-4 py-3">
      <p className="flex items-start gap-2 font-medium text-warn">
        <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
        <span className="min-w-0 [overflow-wrap:anywhere]">
          {current ? `This ${what} was changed${current.updatedBy ? ` by ${actorText(current.updatedBy)}` : ''} on ${new Date(current.updatedAt).toLocaleString()}, after you opened it.` : `This ${what} was deleted after you opened it.`} Nothing was saved.
        </span>
      </p>
      {changes.length > 0 && (
        <ul className="mt-2 space-y-0.5 pl-6 text-13 text-muted-foreground [overflow-wrap:anywhere]">
          {changes.map((c) => (
            <li key={c.name}>
              {c.label}: {c.before} → <span className="text-foreground">{c.after}</span>
            </li>
          ))}
        </ul>
      )}
      <div className="mt-3 flex flex-wrap gap-2 pl-6">
        <Button type="button" variant="outline" size="sm" onClick={onDiscard}>
          {current ? 'Start again from the new version' : 'Discard my values'}
        </Button>
        <Button type="button" variant="outline" size="sm" onClick={onKeep}>
          {current ? 'Keep my values instead' : 'Create it again with my values'}
        </Button>
      </div>
    </div>
  );
}
