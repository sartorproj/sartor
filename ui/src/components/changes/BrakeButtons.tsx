import { useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { CirclePause, CirclePlay, OctagonX } from 'lucide-react';
import { errorMessage } from '@/components/detail/usageQueries';
import { FormField } from '@/components/FormField';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogTitle } from '@/components/ui/dialog';
import { Textarea } from '@/components/ui/textarea';
import { mayResumeChanges, mayStopChanges } from '@/lib/access';
import { useServer } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import { isProblem, type Schemas } from '@/lib/v2/client';
import { listed } from '@/lib/words';
import { BrakeLine } from './BrakeLine';
import { MAX_REASON } from './UndoButton';
import { useApplyingRefresh } from './useApplyingRefresh';

type Brake = Schemas['Brake'];
type Action = 'pause' | 'stop' | 'resume';

const ACTIONS: Record<Action, { text: string; warning?: string; button: string; busy: string }> = {
  pause: { text: 'No more pods get new values until an admin lets it go on. Undoing a change still works, and new pods still get the values of earlier changes.', button: 'Pause', busy: 'Pausing…' },
  stop: {
    text: 'No pod is changed, and new pods start with the values of their workload again, until an admin lets it go on. Running pods keep what they have.',
    warning: 'New pods then start with the old values. If a change raised the memory of a workload that ran out of it, that can happen again. An undo also waits until the changes go on. To take back the changes of a single workload, undo its change instead of stopping.',
    button: 'Stop',
    busy: 'Stopping…',
  },
  resume: { text: 'The agent goes on where it was, and new pods get the values of the changes.', button: 'Go on', busy: 'Asking the agent…' },
};

interface Props {
  cluster: string;
  /** None for the whole cluster. */
  namespace?: string;
  /** What was asked for here, also for the whole cluster. The agent may not have said yet that it does it. */
  level?: 'pause' | 'stop';
  /** What an admin can end here. `agent` is a pause that the agent began by itself. */
  ends?: Brake | 'agent';
  /** The one for the whole cluster, which stays when that of the namespace ends. */
  whole?: Brake;
  /** Namespaces that the agent paused by itself. That ends together with a pause or stop. */
  pausedByAgent?: string[];
}

/** What "Go on" ends. */
function Ending({ meant, cluster, whole, pausedByAgent = [] }: Pick<Props, 'cluster' | 'whole' | 'pausedByAgent'> & { meant: Brake | 'agent' }) {
  return (
    <>
      {meant === 'agent' ? <p>The agent paused by itself, because it had to undo several changes. Look at them first.</p> : <BrakeLine brake={meant} />}
      {meant !== 'agent' && pausedByAgent.length > 0 && (
        <p className="border-l-2 border-warn pl-3 [overflow-wrap:anywhere]">The agent also paused {listed(pausedByAgent)} by itself, because it had to undo several changes. That ends too, so look at them first.</p>
      )}
      {whole && (
        <div className="border-l-2 border-warn pl-3">
          <p>
            All changes in {cluster} stay {whole.level === 'stop' ? 'stopped' : 'paused'} until that ends as well.
          </p>
          <BrakeLine brake={whole} />
        </div>
      )}
    </>
  );
}

/** Pauses or stops the changes in a namespace or cluster, or lets them go on. */
export function BrakeButtons({ cluster, namespace, level, ends, whole, pausedByAgent }: Props) {
  const { info } = useServer();
  const client = useQueryClient();
  const refresh = useApplyingRefresh();
  const [action, setAction] = useState<Action>();
  // The one that the dialog shows, also when the page has another one by now.
  const [meant, setMeant] = useState<Brake | 'agent'>('agent');
  const [replaced, setReplaced] = useState(false);
  const [used, setUsed] = useState(false);
  const [reason, setReason] = useState('');
  const [alsoEnded, setAlsoEnded] = useState<string[]>([]);
  const group = useRef<HTMLDivElement>(null);
  const opener = useRef<HTMLElement>(null);
  const sending = useRef(false);
  const text = reason.trim();
  const tooLong = text.length > MAX_REASON;
  const place = { cluster, namespace };
  const where = namespace ? `in ${namespace}, ${cluster}` : `in all of ${cluster}`;
  const send = useMutation({
    mutationFn: (doing: Action) =>
      doing === 'resume' ? apiV2.endBrake(cluster, namespace, meant === 'agent' ? meant : meant.id) : apiV2.setBrake(cluster, namespace, { level: doing, ...(text && { reason: text }) }),
    onSuccess: (now) => {
      client.setQueryData(['v2', 'applying', cluster], now);
      setAction(undefined);
      setAlsoEnded(now.agentPausesEnded ?? []);
      return refresh(cluster);
    },
    onError: (error) => {
      sending.current = false;
      if (!isProblem(error, 'brake_differs') || !error.brake) return;
      setMeant(error.brake);
      setReplaced(true);
      return refresh(cluster);
    },
  });
  const start = (doing: Action, button: HTMLElement) => {
    send.reset();
    sending.current = false;
    opener.current = button;
    setReason('');
    setReplaced(false);
    setUsed(true);
    if (ends) setMeant(ends);
    setAction(doing);
  };
  // A second click comes before the button is disabled.
  const confirm = (doing: Action) => {
    if (sending.current) return;
    sending.current = true;
    send.mutate(doing);
  };
  const mayStop = mayStopChanges(info, place);
  const mayResume = !!ends && mayResumeChanges(info, place);
  // Once used it stays, without buttons if need be, so that the focus has a place to go.
  if (!used && !mayResume && (!mayStop || level === 'stop')) return null;
  const about = action && ACTIONS[action];
  const title = action === 'pause' ? 'Pause the changes' : action === 'stop' ? 'Stop the changes' : `End the ${meant === 'agent' ? 'pause' : meant.level}`;
  return (
    <div ref={group} tabIndex={-1} role="group" aria-label={`Changes ${where}`} className="flex flex-wrap gap-2 rounded-md focus-visible:outline-2 focus-visible:outline-ring">
      {mayResume && (
        <Button variant="outline" size="sm" aria-label={`Go on ${where}`} onClick={(e) => start('resume', e.currentTarget)}>
          <CirclePlay /> Go on
        </Button>
      )}
      {mayStop && !level && (
        <Button variant="outline" size="sm" aria-label={`Pause ${where}`} onClick={(e) => start('pause', e.currentTarget)}>
          <CirclePause /> Pause
        </Button>
      )}
      {mayStop && level !== 'stop' && (
        <Button variant="outline" size="sm" aria-label={`Stop ${where}`} onClick={(e) => start('stop', e.currentTarget)}>
          <OctagonX /> Stop
        </Button>
      )}
      <p role="status" className="basis-full border-l-2 border-warn pl-3 text-sm [overflow-wrap:anywhere] empty:hidden">
        {alsoEnded.length > 0 && `The agent had also paused ${listed(alsoEnded)} by itself, because it had to undo several changes. That ended too, so look at them.`}
      </p>
      <Dialog open={!!about} onOpenChange={(open) => !open && setAction(undefined)}>
        {about && action && (
          <DialogContent
            onCloseAutoFocus={(e) => {
              e.preventDefault();
              (opener.current?.isConnected ? opener.current : group.current)?.focus();
            }}
          >
            <DialogTitle>
              {title} {where}?
            </DialogTitle>
            {replaced && (
              <p role="alert" className="border-l-2 border-bad pl-3">
                Nothing has ended: somebody replaced what was here with this one in the meantime.
              </p>
            )}
            <DialogDescription>{action === 'resume' && whole ? 'Nothing goes on yet.' : about.text}</DialogDescription>
            {about.warning && <p className="border-l-2 border-warn pl-3">{about.warning}</p>}
            {action === 'resume' ? (
              <Ending meant={meant} cluster={cluster} whole={whole} pausedByAgent={pausedByAgent} />
            ) : (
              <FormField label="Why" hint="Shown to everybody who can see the cluster" error={tooLong ? `At most ${MAX_REASON} characters` : undefined}>
                {(props) => <Textarea {...props} value={reason} onChange={(e) => setReason(e.target.value)} className="min-h-14" />}
              </FormField>
            )}
            {send.error && !(replaced && isProblem(send.error, 'brake_differs')) && (
              <p role="alert" className="text-bad [overflow-wrap:anywhere]">
                That didn&apos;t work: {errorMessage(send.error)}
              </p>
            )}
            <DialogFooter>
              <Button variant="ghost" onClick={() => setAction(undefined)}>
                Cancel
              </Button>
              <Button variant={action === 'stop' ? 'destructive' : 'default'} disabled={send.isPending || tooLong} onClick={() => confirm(action)}>
                {send.isPending ? about.busy : about.button}
              </Button>
            </DialogFooter>
          </DialogContent>
        )}
      </Dialog>
    </div>
  );
}
