import { useEffect, useRef, useState, type RefObject } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { GitPullRequest } from 'lucide-react';
import { Link } from 'react-router';
import { errorMessage } from '@/components/detail/usageQueries';
import { useFeature } from '@/components/FeatureState';
import { Pill } from '@/components/ops';
import { Facts, Panel, ValueChange, type Fact } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogFooter, DialogTitle, DialogTrigger } from '@/components/ui/dialog';
import { costText, fixReason, fixValues, fixWaits, knowsFixes, noFixNote } from '@/lib/alerts';
import { workloadPath } from '@/lib/paths';
import { targetText } from '@/lib/recorded';
import { mayFix } from '@/lib/rights';
import { useServer } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import { isProblem, ProblemError, type Schemas } from '@/lib/v2/client';
import { aboutKey } from '@/lib/v2/queries';
import { cn } from '@/lib/utils';

type Fix = Schemas['AlertFix'];

const changePath = (id: string) => `/changes/${encodeURIComponent(id)}`;

function Values({ fix }: { fix: Fix }) {
  const values = fixValues(fix);
  const several = new Set(values.map((v) => v.container)).size > 1;
  const facts: Fact[] = [
    ...values.map((v) => ({ label: several ? `${v.container}: ${v.label}` : v.label, value: <ValueChange from={v.from} to={v.to} /> })),
    ...(fix.costPerMonth ? [{ label: 'Cost', value: costText(fix.costPerMonth) }] : []),
    ...(fix.target ? [{ label: 'File', value: <span className="font-mono text-13 font-normal">{targetText(fix.target)}</span> }] : []),
  ];
  return facts.length > 0 ? <Facts layout="rows" facts={facts} /> : null;
}

/** What is known about a request that failed. The server goes on with a fix that it began to send, also when nobody waits for the answer. */
function failureOf(error: unknown): { kind: 'changed' | 'gone' | 'sending' | 'unknown' | 'refused'; text: string } {
  const text = errorMessage(error);
  if (isProblem(error, 'fix_changed')) return { kind: 'changed', text: 'The fix is another one by now. If somebody had sent the earlier one already, it can still go to Git. Look at the new one and at the changes first.' };
  if (isProblem(error, 'fix_not_possible')) return { kind: 'gone', text: 'This fix is not possible any more, and nothing was sent.' };
  if (isProblem(error, 'timeout') && error.status === 503) return { kind: 'sending', text: 'Sartor is still sending the fix to Git. This page shows what becomes of it.' };
  if (error instanceof ProblemError && (error.status < 400 || error.status >= 500)) return { kind: 'unknown', text: `It isn't known whether the fix was sent: ${text}. Look at the changes before you send it again.` };
  return { kind: 'refused', text: `Nothing was sent: ${text}` };
}

/** Lives as long as the panel, because the alert is read again after an answer and the fix can be another one or gone by then. */
function useProposal(alert: Schemas['AlertDetail']) {
  const client = useQueryClient();
  // What is shown stays while the question is open, so that nobody sends values they haven't seen.
  const [shown, setShown] = useState<Fix>();
  const close = () => setShown(undefined);
  const about = aboutKey(alert);
  const { mutate, data, variables, error, isPending, reset } = useMutation({
    mutationFn: ({ version }: { version: string; about: string }) => apiV2.proposeAlertFix(alert.id, version),
    onSettled: () => client.invalidateQueries({ queryKey: ['v2', 'alert', alert.id] }),
    onSuccess: close,
    onError: (e) => {
      if (failureOf(e).kind !== 'refused') close();
    },
  });
  // The same fix can be offered again after a request ended, and then it needs its button back.
  const over = !!data && (alert.proposedFix?.state !== 'ready' || variables.about !== about || alert.proposedFix.version !== variables.version);
  useEffect(() => {
    if (over) reset();
  }, [over, reset]);
  const failure = error ? failureOf(error) : undefined;
  // The alert was read again before the error is here, so what changes from now on is the answer.
  const open = failure?.kind === 'sending' || failure?.kind === 'unknown';
  const { state, change, reason } = alert.proposedFix;
  const now = JSON.stringify([about, state, change, reason]);
  const then = useRef<string>(undefined);
  useEffect(() => {
    if (!open) then.current = undefined;
    else if (then.current === undefined) then.current = now;
    else if (then.current !== now) reset();
  }, [open, now, reset]);
  return {
    shown,
    sent: over ? undefined : data,
    isPending,
    failure,
    open: (fix: Fix) => { reset(); setShown(fix); },
    close,
    send: () => mutate({ version: shown!.version!, about }),
  };
}

function OpenPullRequest({ fix, offered, proposal, panel }: { fix: Fix; offered: boolean; proposal: ReturnType<typeof useProposal>; panel: RefObject<HTMLDivElement | null> }) {
  const { shown, sent, isPending, failure } = proposal;
  if (sent && offered) {
    return (
      <p role="status" className="px-4 pb-4">
        {sent.waitingFor?.code === 'approval' ? 'Somebody has to approve it before there is a pull request.' : 'The change is on its way.'}{' '}
        <Link to={changePath(sent.id)} className="font-medium text-primary hover:underline">See what becomes of it</Link>
      </p>
    );
  }
  return (
    <Dialog open={!!shown} onOpenChange={(next) => (next ? proposal.open(fix) : proposal.close())}>
      {offered && (
        <div className="px-4 pb-4 pt-3">
          <DialogTrigger asChild>
            <Button className="w-full" disabled={isPending}>
              <GitPullRequest aria-hidden />
              Open pull request
            </Button>
          </DialogTrigger>
        </div>
      )}
      <DialogContent
        onCloseAutoFocus={(event) => {
          // After an answer the button can be gone, and the panel says what came of it.
          if (!isPending) return;
          event.preventDefault();
          panel.current?.focus({ preventScroll: true });
        }}
      >
        <DialogTitle>Open a pull request with these values?</DialogTitle>
        <DialogDescription>Nothing changes in the cluster until somebody merges it. Policies count as for every other change, and one of them can require that somebody approves it first.</DialogDescription>
        {shown && <div className="-mx-4"><Values fix={shown} /></div>}
        {failure?.kind === 'refused' && <p role="alert" className="text-bad [overflow-wrap:anywhere]">{failure.text}</p>}
        <DialogFooter>
          <DialogClose asChild><Button variant="outline">Cancel</Button></DialogClose>
          <Button disabled={isPending} onClick={proposal.send}>{isPending ? 'Opening…' : 'Open pull request'}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** What would help, to read before it goes to Git. Left out when the server can't work out fixes. */
export function FixPanel({ alert, className }: { alert: Schemas['AlertDetail']; className?: string }) {
  const { info } = useServer();
  const enabled = useFeature('alertFixes');
  const fix = alert.proposedFix;
  const proposal = useProposal(alert);
  const panel = useRef<HTMLDivElement>(null);
  const { failure } = proposal;
  if (!enabled || !knowsFixes(fix)) return null;
  const reason = fixReason(fix);
  const none = noFixNote(fix);
  const allowed = mayFix(info, alert.workload);
  return (
    <div ref={panel} tabIndex={-1} role="group" aria-label="Fix of the alert" className={cn('min-w-0 rounded-lg focus:outline-none focus-visible:outline-2 focus-visible:outline-ring', className)}>
      <Panel title="Proposed fix" note={fix.state === 'blocked' && <Pill tone="warn">Blocked</Pill>} flush>
        {failure && failure.kind !== 'refused' && (
          <p role={failure.kind === 'sending' ? 'status' : 'alert'} className="mx-4 mb-3 rounded-md border border-warn/30 bg-warn/10 p-3 [overflow-wrap:anywhere]">
            {failure.text}{failure.kind !== 'gone' && <> <Link to="/changes" className="font-medium text-primary hover:underline">See the changes</Link></>}
          </p>
        )}
        {fix.state === 'pending' && <><p className="px-4 pb-3 text-muted-foreground [overflow-wrap:anywhere]">{reason ?? 'Being worked out…'}</p>{!fix.after && <Loading what="the proposed fix" rows={3} />}</>}
        {none && <State kind={none.kind} title={none.title}>{reason}</State>}
        {(fix.state === 'ready' || fix.state === 'alreadyOpen') && reason && <p className="px-4 pb-3 [overflow-wrap:anywhere]">{reason}</p>}
        {(fix.state !== 'notPossible' || fix.outcome) && <Values fix={fix} />}
        {fix.state === 'alreadyOpen' && (
          <p className="border-t border-border px-4 py-3">
            {!fixWaits(fix) && 'There is a pull request with these values already. '}
            {fix.change && <Link to={changePath(fix.change)} className="font-medium text-primary hover:underline">Open the change</Link>}
          </p>
        )}
        {none && (fix.change || (fix.recommendation && alert.workload)) && (
          <p className="flex flex-wrap gap-x-4 gap-y-1 border-t border-border px-4 py-3">
            {fix.change && <Link to={changePath(fix.change)} className="font-medium text-primary hover:underline">Open the change</Link>}
            {fix.recommendation && alert.workload && <Link to={workloadPath(alert.workload)} className="font-medium text-primary hover:underline">See the usual recommendation</Link>}
          </p>
        )}
        {allowed && <OpenPullRequest fix={fix} offered={fix.state === 'ready' && !!fix.version} proposal={proposal} panel={panel} />}
        {fix.state === 'ready' && !allowed && <p className="border-t border-border px-4 py-3 text-13 text-muted-foreground">{info?.caller.authenticated === false ? 'Opening the pull request needs sign-in or an API key, and this server has neither.' : 'Opening the pull request needs the role operator for this workload.'}</p>}
      </Panel>
    </div>
  );
}
