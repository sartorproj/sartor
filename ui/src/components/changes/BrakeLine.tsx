import { brakeNote } from '@/lib/applying';
import { actorText } from '@/lib/changePhase';
import { when } from '@/lib/format';
import type { Schemas } from '@/lib/v2/client';
import { sentence } from '@/lib/words';

/** Who paused or stopped the changes, when and why, and whether the agent knows. */
export function BrakeLine({ brake }: { brake: Schemas['Brake'] }) {
  const note = brakeNote(brake);
  return (
    <p className="text-13 text-muted-foreground [overflow-wrap:anywhere]">
      {brake.level === 'stop' ? 'Stopped' : 'Paused'} by {actorText(brake.by)} on {when(brake.at)}
      {brake.reason ? `: ${sentence(brake.reason)}` : '.'}
      {note && <span className={brake.error ? 'text-bad' : 'text-warn'}> {note}</span>}
    </p>
  );
}
