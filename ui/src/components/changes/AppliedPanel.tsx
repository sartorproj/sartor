import { useMutation } from '@tanstack/react-query';
import { GitPullRequest } from 'lucide-react';
import { Link, useNavigate } from 'react-router';
import { errorMessage } from '@/components/detail/usageQueries';
import { Pill } from '@/components/ops';
import { Panel } from '@/components/Page';
import { State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { mayOverride, mayStopChanges } from '@/lib/access';
import { differsFromGit, hasEarlierValues, isHeldUp, isPartlyUndone, isUndoable, isUndoRepeated, lastLook, LESS_MEMORY, lessMemory, liveText, newPodsTexts, stageOfChange, UNDO_WAITS, type Place } from '@/lib/applying';
import { actorText } from '@/lib/changePhase';
import { when } from '@/lib/format';
import { useServer } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import type { Schemas } from '@/lib/v2/client';
import { sentence } from '@/lib/words';
import { BrakeLine } from './BrakeLine';
import { Notices } from './Notices';
import { UndoButton } from './UndoButton';
import { useApplyingRefresh } from './useApplyingRefresh';
import { usePlace } from './usePlace';

function Undo({ undo, over, waits }: { undo: Schemas['ChangeUndo']; over: boolean; waits?: Place['undoWaits'] }) {
  return (
    <div className="[overflow-wrap:anywhere]">
      <p>
        <span className="font-medium">
          {undo.onlyMore ? 'Sartor' : actorText(undo.requestedBy)} {over ? 'undid it' : 'undoes it'}, asked on {when(undo.requestedAt)}.
        </span>{' '}
        {sentence(undo.message)}
        {undo.onlyMore && ' Running pods only get CPU and memory back, and don\'t lose any.'}
      </p>
      {!over && undo.error && (
        <p role="status" className="mt-1 text-bad">
          The agent didn&apos;t do it{isUndoRepeated(undo) && ' yet'}: {sentence(undo.error)} {isUndoRepeated(undo) ? 'Sartor asks it again about every 30 seconds.' : "Sartor doesn't ask it any more."}
        </p>
      )}
      {!over && waits && <p className="mt-1 text-warn">{UNDO_WAITS[waits]}</p>}
      {!over && !waits && !undo.error && !undo.sentAt && <p className="mt-1 text-warn">The agent wasn&apos;t told yet. It is told as soon as it is connected.</p>}
    </div>
  );
}

/** Git still says something else, and what helps: a pull request with what new pods have now. */
function DiffersFromGit({ change, canApply }: { change: Schemas['Change']; canApply: boolean }) {
  const { info } = useServer();
  const navigate = useNavigate();
  const refresh = useApplyingRefresh();
  const write = useMutation({
    mutationFn: () => apiV2.openPullRequest(change.id),
    onSuccess: async (made) => {
      await refresh(made.workload.cluster);
      navigate(`/changes/${encodeURIComponent(made.id)}`);
    },
  });
  return (
    <Panel flush>
      <State
        kind="partial"
        title="The cluster differs from Git"
        action={
          canApply && mayOverride(info, change.workload) && (
            <Button variant="outline" disabled={write.isPending} onClick={() => write.mutate()}>
              <GitPullRequest /> {write.isPending ? 'Writing to Git…' : 'Open a pull request'}
            </Button>
          )
        }
      >
        The agent gives the values to the pods. The workload itself and its file still have the old ones, and Argo CD or Flux don&apos;t show the difference. A pull request writes the values to Git{!canApply && ', and can be opened when the agent can apply changes again'}.
        {write.error && (
          <p role="alert" className="mt-2 text-bad">
            There is no pull request: {errorMessage(write.error)}
          </p>
        )}
      </State>
    </Panel>
  );
}

const IN_GIT: Record<string, string> = {
  Waiting: 'Sartor opens a pull request with the values, but that did not work yet.',
  WaitingForApproval: 'The pull request with the values waits for an approval. Until it is merged, Git has the old ones. A sync from Git changes nothing about the pods.',
  Opened: 'Sartor opened a pull request with the values. Until it is merged, Git has the old ones. A sync from Git changes nothing about the pods.',
  NotNeeded: 'Sartor leaves it as it is.',
  Closed: 'Sartor closed the pull request with the values, because the change was undone.',
};

/** What became of the pull request that Sartor opens by itself. */
function InGit({ state, message, change, tryAt }: Schemas['AppliedInGit']) {
  return (
    <p className="[overflow-wrap:anywhere]">
      <span className="font-medium">In Git:</span> {Object.hasOwn(IN_GIT, state) ? IN_GIT[state] : state}
      {message && <span className="text-muted-foreground"> {sentence(message)}</span>}
      {(state === 'Waiting' || state === 'Opened') && tryAt && <span className="text-muted-foreground"> It tries again after {when(tryAt)}.</span>}{' '}
      {change && (
        <Link to={`/changes/${encodeURIComponent(change)}`} className="text-primary underline underline-offset-2">
          {state === 'WaitingForApproval' ? 'Show what waits' : 'Show the pull request'}
        </Link>
      )}
    </p>
  );
}

/** That all changes there are paused or stopped, which counts more than how far this one is. */
function Held({ cluster, place: { state, brake } }: { cluster: string; place: Place }) {
  return (
    <div className="grid gap-1 border-l-2 border-warn pl-3">
      {state.text && <p>{state.text}</p>}
      {brake && <BrakeLine brake={brake} />}
      <p className="text-13">
        <Link to={`/changes/without-git?${new URLSearchParams({ cluster })}`} className="text-primary hover:underline">
          All changes without Git in {cluster}
        </Link>
      </p>
    </div>
  );
}

/** Until when a stage lasts in which no pod with less memory was tried. */
const TRYING: ReadonlySet<string | undefined> = new Set(['Checking', 'First', 'Batches']);

/** How far the agent is with a change, and what can be done about it. */
export function AppliedPanel({ change }: { change: Schemas['Change'] }) {
  const { info } = useServer();
  const { applied, workload } = change;
  const { place, loading } = usePlace(change);
  if (!applied) return null;
  const { entry, stopped = false } = place ?? {};
  const { label, tone, hint } = stageOfChange(applied, entry);
  const held = isHeldUp(applied);
  const live = liveText(applied, place);
  const rest = isPartlyUndone(entry);
  const over = applied.phase === 'Undone' && !rest;
  const undoable = isUndoable(change, entry) && mayStopChanges(info, workload);
  const paused = place && place.state.label !== 'On';
  const newPods = entry && !stopped && (rest || hasEarlierValues({ entry, stopped })) ? newPodsTexts(entry) : [];
  return (
    <>
      <Panel title="In the cluster" note={applied.since && `since ${when(applied.since)}`}>
        <div className="grid gap-4">
          <div className="flex flex-wrap items-start justify-between gap-x-6 gap-y-3">
            <div className="min-w-0 max-w-[70ch]">
              <p className="flex flex-wrap items-center gap-x-3 gap-y-1">
                <Pill tone={tone}>{label}</Pill>
                {applied.automatic && <Pill>Automatic</Pill>}
                {held && <Pill tone="warn">Held up</Pill>}
                {paused && <Pill tone={place.state.tone}>{place.state.label}</Pill>}
                {live && <span className="font-medium">{live}</span>}
              </p>
              {/* The stages say what new pods get, which isn't so while everything is stopped. */}
              {hint && !held && !stopped && <p className="mt-2 text-muted-foreground">{hint}</p>}
              {TRYING.has(applied.phase) && lessMemory(change).some && <p className="mt-1 text-muted-foreground">{LESS_MEMORY}</p>}
              {newPods.length > 0 && (
                <p className="mt-1 [overflow-wrap:anywhere]">
                  {rest ? 'New pods get' : 'New pods still get the values of an earlier change'}: {newPods.join('; ')}.
                </p>
              )}
              {held && (
                <p className="mt-2 text-warn">
                  An annotation turns Sartor off here, so no other running pod is changed. Those that have the values keep them{!stopped && ', and new pods still get them'}.{undoable && ' Undo the change to give them the values of the workload again.'}
                </p>
              )}
              {applied.message && <p className="mt-1 text-muted-foreground [overflow-wrap:anywhere]">The agent says: {sentence(applied.message)}</p>}
            </div>
            {undoable && <UndoButton change={change.id} workload={`${workload.namespace}/${workload.name}`} rest={rest} waits={place?.undoWaits} />}
          </div>
          {paused && <Held cluster={workload.cluster} place={place} />}
          {place && !place.canApply && <p className="border-l-2 border-warn pl-3">The agent can&apos;t apply changes now, so it doesn&apos;t go on with this one. This is what it reported last.</p>}
          {applied.inGit && !(over && applied.inGit.state === 'Waiting') && <InGit {...applied.inGit} />}
          {applied.undo && <Undo undo={applied.undo} over={over || (rest && applied.undo.onlyMore)} waits={place?.undoWaits} />}
          {!!applied.notices?.length && (
            <div className="grid gap-2">
              {lastLook(applied) && <p className="text-muted-foreground">What the agent saw on {lastLook(applied)}:</p>}
              <Notices notices={applied.notices} />
            </div>
          )}
        </div>
      </Panel>
      {!loading && !['Opened', 'WaitingForApproval'].includes(applied.inGit?.state ?? '') && differsFromGit(change, { entry, stopped }) && <DiffersFromGit change={change} canApply={place?.canApply ?? true} />}
    </>
  );
}
