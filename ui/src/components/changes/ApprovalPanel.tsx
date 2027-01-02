import { useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { AlertTriangle, ArrowRight, Check, X } from 'lucide-react';
import { Link } from 'react-router';
import { isInCluster, LESS_MEMORY, lessMemory } from '@/lib/applying';
import { APPROVAL_DOCS, approvalState, decisionProblem, isPullRequest, isTooUnknown, lateDecision, ownReason, requestersText, rulesThatChanged, wayText, type Approval } from '@/lib/approval';
import { places, resourceName, scalingTargets, targetLabel, unknownFields, type Difference } from '@/lib/approvalContent';
import { webUrl } from '@/lib/changeHistory';
import { actorText } from '@/lib/changePhase';
import { exactValues } from '@/lib/exactValues';
import { editedFiles, editValue, otherLabel, visible, type EditedFile } from '@/lib/fileChanges';
import { pluralCount, when } from '@/lib/format';
import { useServer } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import { isProblem, type Schemas } from '@/lib/v2/client';
import { sentence } from '@/lib/words';
import { FormField } from '../FormField';
import { Pill } from '../ops';
import { Panel } from '../Page';
import { Button } from '../ui/button';
import { Textarea } from '../ui/textarea';

type Change = Schemas['Change'];

const MAX_COMMENT = 1000;

/** The values as the server sent them. Nothing is rounded or left out, because this is what is approved. */
function ExactValues({ change }: { change: Change }) {
  const { verticalPodAutoscalers: bounds = [], alignedResources: aligned = [] }: Partial<Approval> = change.approval ?? {};
  const targets = scalingTargets(change);
  return (
    <div className="space-y-4">
      {change.written.length === 0 && targets.length === 0 && bounds.length === 0 && <p className="text-13 text-warn">The server doesn&apos;t say which values this change has.</p>}
      {exactValues(change).map(({ container, values }) => (
        <div key={container}>
          <p className="mb-1.5 text-xs text-muted-foreground [overflow-wrap:anywhere]">
            Container <span className="font-mono text-foreground">{container}</span>
          </p>
          <dl className="grid gap-x-6 gap-y-2 sm:grid-cols-2">
            {values.map((v) => (
              <div key={v.what} className="min-w-0 text-13">
                <dt className="text-xs text-muted-foreground">{v.what}</dt>
                <dd className="flex flex-wrap items-center gap-x-1.5 font-mono [overflow-wrap:anywhere]">
                  <span className="text-muted-foreground">{v.before}</span>
                  {v.after === undefined ? (
                    <span className="font-sans text-xs text-muted-foreground">stays as it is</span>
                  ) : (
                    <>
                      <ArrowRight aria-label="to" className="h-3 w-3 shrink-0 text-muted-foreground" />
                      <span className="font-semibold text-foreground">{v.after}</span>
                    </>
                  )}
                </dd>
              </div>
            ))}
          </dl>
        </div>
      ))}
      {targets.length > 0 && (
        <Group title="Scaling targets">
          {targets.map((t, i) => (
            <li key={i}>
              {targetLabel(t)}: <FromTo from={t.from} to={t.to} />
            </li>
          ))}
        </Group>
      )}
      {bounds.length > 0 && (
        <Group title="Bounds calculated for VerticalPodAutoscalers">
          {bounds.map((b) => (
            <li key={`${b.name}/${b.container}`}>
              {b.name}, container {b.container}: {bound('at least', b.minAllowed)}
              {b.minAllowed && b.maxAllowed && ', '}
              {bound('at most', b.maxAllowed)}
              {!b.minAllowed && !b.maxAllowed && 'the server doesn\'t say which'}
            </li>
          ))}
        </Group>
      )}
      {aligned.length > 0 && (
        <p className="text-13 text-muted-foreground">
          The {aligned.map((r) => (r === 'memory' ? 'memory' : resourceName(r))).join(' and ')} request{aligned.length > 1 ? 's are' : ' is'} calculated for a scaling target in percent, so that the autoscaler adds pods at the right usage.
        </p>
      )}
    </div>
  );
}

function FromTo({ from, to }: { from: string; to: string }) {
  return (
    <span className="font-mono">
      <span className="text-muted-foreground">{from}</span> <ArrowRight aria-label="to" className="inline h-3 w-3 text-muted-foreground" /> <span className="font-semibold">{to}</span>
    </span>
  );
}

function Group({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <div>
      <p className="mb-1.5 text-xs text-muted-foreground">{title}</p>
      <ul className="space-y-1.5 text-13 [overflow-wrap:anywhere]">{children}</ul>
    </div>
  );
}

const bound = (words: string, values: Record<string, string> | undefined) =>
  values && (
    <>
      {words}{' '}
      {Object.entries(values).map(([resource, value], i) => (
        <span key={resource}>
          {i > 0 && ' and '}
          <span className="font-mono font-semibold">{value}</span> {resource === 'memory' ? 'memory' : resourceName(resource)}
        </span>
      ))}
    </>
  );

type Row = [string, React.ReactNode];

function Rows({ rows }: { rows: Row[] }) {
  return (
    <dl className="grid grid-cols-[auto_minmax(0,1fr)] content-start gap-x-4 gap-y-1.5 text-13">
      {rows.map(([label, value]) => (
        <div key={label} className="contents">
          <dt className="max-w-40 text-muted-foreground [overflow-wrap:anywhere]">{label}</dt>
          <dd className="[overflow-wrap:anywhere]">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

const PolicyLink = ({ name }: { name: string }) => (
  <Link to={`/policies/${encodeURIComponent(name)}`} className="text-primary underline underline-offset-2">
    {name}
  </Link>
);

/** Who asked, which rules are behind it, and what was decided. */
function Who({ change, approval: a }: { change: Change; approval: Approval }) {
  const rows: Row[] = [['Asked for by', `${requestersText(change) ?? 'Sartor itself'}${a.allowSelf && a.requesters.length > 0 ? ` (${a.requesters.length > 1 ? 'they' : 'who'} can also approve it)` : ''}`]];
  if (a.ruleChanges.length > 0) {
    rows.push([
      'Rules that changed',
      <ul>
        {rulesThatChanged(a.ruleChanges).map((r) => (
          <li key={r.policy ?? ''}>
            {r.policy === undefined ? 'The override of the workload' : r.deleted ? `The policy ${r.policy}` : <PolicyLink name={r.policy} />}
            <span className="text-muted-foreground">, {r.newest}{r.earlier && `. Before that: ${r.earlier}`}</span>
          </li>
        ))}
      </ul>,
    ]);
  }
  rows.push(
    [
      'Required by',
      a.automatic ? (
        'Nobody. A policy lets Sartor apply what it recommends.'
      ) : !a.policies.length && a.applyWith === 'agent' ? (
        'No policy. Each change without Git needs an approval.'
      ) : (
        <ul>
          {a.policies.map((p) => (
            <li key={p.name}>
              <PolicyLink name={p.name} />
              <span className="text-muted-foreground">, changed by {actorText(p.updatedBy)} on {when(p.updatedAt)}</span>
            </li>
          ))}
        </ul>
      ),
    ],
    ['Asked on', when(a.requestedAt)],
  );
  if (a.expiresAt) rows.push([a.state === 'approved' ? 'Can be used until' : 'Decide until', when(a.expiresAt)]);
  if (a.decision) rows.push([a.state === 'rejected' ? 'Rejected by' : 'Approved by', `${actorText(a.decision.by)} on ${when(a.decision.at)}`]);
  if (a.decision?.comment) rows.push(['Comment', <span className="whitespace-pre-line">{a.decision.comment}</span>]);
  if (a.endedAt) rows.push(['Ended on', when(a.endedAt)]);
  if (a.message) rows.push(['Why it ended', a.message]);
  return <Rows rows={rows} />;
}

/** Where the values are written, or who applies them, and how. */
function Where({ change, approval: a }: { change: Change; approval: Approval }) {
  const url = webUrl(a.pullRequest?.url);
  const byPullRequest = isPullRequest(a);
  const rows: Row[] = [
    ['Applied with', wayText(a) ?? <span className="font-mono">{a.applyWith}</span>],
    ...(byPullRequest ? [['Pull request', a.pullRequest ? <>Updates {url ? <a href={url} target="_blank" rel="noopener noreferrer" className="text-primary hover:underline">#{a.pullRequest.number}</a> : `#${a.pullRequest.number}`}, which is open</> : 'A new one'] as Row] : []),
    ...places(change).map((p): Row => [p.label, p.code ? <span className="font-mono">{visible(p.value)}</span> : p.value]),
  ];
  if (isInCluster(a)) {
    const less = lessMemory(change);
    return (
      <div className="border-t border-border pt-4">
        <p className="mb-2 text-xs text-muted-foreground">How the values are applied</p>
        <Rows rows={rows} />
        <p className="mt-2 max-w-[70ch] text-13 text-muted-foreground">
          {!less.only && 'The agent gives them to one running pod first. The others follow when that one does well for 10 minutes, and new pods get them too. '}{a.automatic ? 'Once the first pod does well, Sartor opens a pull request with them. Until it is merged, the workload and its file keep the old values.' : 'Nothing is written to Git, so the workload and its file keep the old values.'}
        </p>
        {less.some && (
          <p className="mt-2 flex max-w-[70ch] items-start gap-2 text-13 text-warn">
            <AlertTriangle aria-hidden className="mt-0.5 h-4 w-4 shrink-0" />
            {LESS_MEMORY}
          </p>
        )}
      </div>
    );
  }
  const half = Math.ceil(rows.length / 2);
  return (
    <div className="border-t border-border pt-4">
      <p className="mb-2 text-xs text-muted-foreground">Where the values are written</p>
      <div className="grid grid-cols-1 gap-x-6 gap-y-1.5 lg:grid-cols-2">
        <Rows rows={rows.slice(0, half)} />
        <Rows rows={rows.slice(half)} />
      </div>
    </div>
  );
}

function Files({ files }: { files: EditedFile[] }) {
  return files.map(({ path, parts }) => (
    <div key={path} className="overflow-hidden rounded-md border border-border">
      <p className="border-b border-border bg-muted/40 px-3 py-1.5 font-mono text-13 [overflow-wrap:anywhere]">{visible(path)}</p>
      {parts.map(({ label, edits }) => (
        <div key={label ?? ''} className="border-b border-border/60 last:border-b-0">
          {label && <p className="px-3 pt-2 text-13 font-medium [overflow-wrap:anywhere]">{label}</p>}
          <ul className="py-1">
            {edits.map((e, i) => (
              <li key={i} className={`grid gap-x-4 gap-y-0.5 px-3 py-1 text-13 lg:grid-cols-[minmax(0,1fr)_minmax(0,18rem)] ${e.other ? 'bg-bad/10' : e.follows ? 'bg-warn/10' : ''}`}>
                <span className="min-w-0 font-mono text-xs leading-5 text-muted-foreground [overflow-wrap:anywhere]">{visible(e.field)}</span>
                <span className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
                  <span className="font-mono [overflow-wrap:anywhere]">
                    <span className="text-muted-foreground">{e.from === undefined ? <span className="font-sans">not set</span> : editValue(e.from)}</span> <ArrowRight aria-label="to" className="inline h-3 w-3 text-muted-foreground" />{' '}
                    <span className="font-semibold">{e.to === undefined ? <span className="font-sans">removed</span> : editValue(e.to)}</span>
                  </span>
                  {e.other ? (
                    <Pill tone="bad" className="whitespace-normal [overflow-wrap:anywhere]">
                      <AlertTriangle aria-hidden /> For {e.other}
                    </Pill>
                  ) : (
                    e.follows && (
                      <Pill tone="warn">
                        <AlertTriangle aria-hidden /> Also changes
                      </Pill>
                    )
                  )}
                </span>
              </li>
            ))}
          </ul>
        </div>
      ))}
    </div>
  ));
}

/** The complete list, so nothing is ever left out of it. */
function InGit({ change, approval: a }: { change: Change; approval: Approval }) {
  if (!isPullRequest(a) && a.fileChanges.length === 0) return null;
  const [certain, otherwise] = [false, true].map((open) => editedFiles(change, a.fileChanges.filter((e) => !!e.openPullRequest === open)));
  const count = a.fileChanges.filter((e) => !e.openPullRequest).length;
  const along = [...certain, ...otherwise].flatMap((f) => f.parts.flatMap((p) => p.edits)).filter((e) => e.follows && !e.other).length;
  const objects = a.fileChanges.flatMap((e) => e.otherObject ?? []);
  const others = [...new Set(objects.map(otherLabel))];
  return (
    <section aria-labelledby="in-git" className="space-y-3 border-t border-border pt-4">
      <div className="space-y-1">
        <h3 id="in-git" className="text-13 font-medium">
          Everything that changes in Git
        </h3>
        <p className="text-13 text-muted-foreground">
          {a.fileChanges.length === 0
            ? !a.hiddenFileChanges && "This request is from a version of the server that didn't list it. Sartor asks again with the list."
            : `${pluralCount(count, 'value')} in ${pluralCount(certain.length, 'file')}${a.hiddenFileChanges ? ', and more that you can\u2019t see' : '. Sartor writes nothing else'}. What is above and not in this list stays in Git as it is.`}
        </p>
      </div>
      {a.hiddenFileChanges && (
        <Note tone="bad">
          Something else changes too, in a namespace that you can&rsquo;t see. It isn&apos;t in this list. Somebody with the role approver or admin there as well has to approve this.
        </Note>
      )}
      {others.length > 0 && (
        <Note tone="bad">
          This also changes something other than this workload: {others.join('; ')}. Whoever approves needs the role approver or admin there too
          {objects.some((o) => !o.namespace) && ', and for the whole cluster where the file has no namespace'}.
        </Note>
      )}
      {along > 0 && (
        <Note>
          {along === 1 ? "1 value also changes, but isn't" : `${along} values also change, but aren't`} among the calculated ones above. {along === 1 ? 'It is' : 'They are'} marked in the list.
        </Note>
      )}
      <Files files={certain} />
      {otherwise.length > 0 && (
        <>
          <p className="text-13 text-muted-foreground">
            Sartor closes the open pull request{a.pullRequest ? ` #${a.pullRequest.number}` : ''} first, because its values are too low. Only if it can&apos;t, it changes that one instead:
          </p>
          <Files files={otherwise} />
        </>
      )}
    </section>
  );
}

const BOX = 'rounded-md border px-3 py-2 text-13';
const WARNING = `${BOX} border-warn/30 bg-warn/10 text-warn`;

function Note({ tone = 'warn', children }: { tone?: 'warn' | 'bad'; children: React.ReactNode }) {
  return (
    <p className={`flex items-start gap-2 ${tone === 'bad' ? `${BOX} border-bad/30 bg-bad/10 text-bad` : WARNING}`}>
      <AlertTriangle aria-hidden className="mt-0.5 h-4 w-4 shrink-0" />
      <span className="min-w-0 [overflow-wrap:anywhere]">{children}</span>
    </p>
  );
}

/** A newer server can write something that this page has no place for. Whoever approves has to know that. */
function Unknown({ change }: { change: Change }) {
  const fields = unknownFields(change);
  if (fields.length === 0) return null;
  return (
    <div role="status" className={`space-y-1 ${WARNING}`}>
      <p>The server also sends this, and this version of the UI doesn&apos;t know what it means. Update the UI, or look at it closely before you approve.</p>
      <ul className="[overflow-wrap:anywhere]">
        {fields.map((f, i) => (
          <li key={i} className="font-mono">
            {f.field}: {f.value}
          </li>
        ))}
      </ul>
    </div>
  );
}

const WHY_NOT: Record<string, string> = {
  session_required: 'Only somebody who signed in with a browser can approve this.',
  forbidden: 'To approve this, you need the role approver or admin for this workload.',
};

/** Decides about exactly the change it is given: its digest goes along, and the server refuses any other. */
type Doing = 'approve' | 'reject';

function Decide({ change, approval, me, outdated, onDecided, onFailed }: { change: Change; approval: Approval; me?: string; outdated: boolean; onDecided: () => void; /** Until the page has what the server has now. */ onFailed: (error: Error, doing: Doing) => Promise<unknown> }) {
  const client = useQueryClient();
  const [comment, setComment] = useState('');
  const [missing, setMissing] = useState(false);
  const { approve = false, reject = false, code, message } = approval.mayDecide ?? {};
  const text = comment.trim();
  const decide = useMutation({
    mutationFn: ({ doing, digest, comment }: { doing: Doing; digest: string; comment: string }) =>
      doing === 'approve' ? apiV2.approveChange(change.id, { digest, ...(comment && { comment }) }) : apiV2.rejectChange(change.id, { digest, comment }),
    onSuccess: (decided) => {
      // The page can have it under an earlier id.
      client.setQueriesData<Schemas['ChangeDetail']>({ queryKey: ['v2', 'change'] }, (now) => (now?.id === change.id ? { ...now, ...decided } : now));
      onDecided();
    },
    onError: (error, { doing }) => onFailed(error, doing),
  });
  const start = (doing: Doing) => {
    if (decide.isPending) return;
    if (doing === 'reject' && !text) return setMissing(true);
    setMissing(false);
    decide.mutate({ doing, digest: approval.digest, comment: text });
  };
  const own = !approve && code === 'own_request';
  // The role for the workload is enough to reject, but not for what else changes with it.
  const elsewhere = !approve && reject && code === 'forbidden';
  const why = elsewhere ? 'You can reject this, but not approve it: it also changes something where you aren\u2019t approver or admin. Somebody who is has to approve it.' : own ? ownReason(change, me) : code === 'requester_unknown' ? `You can reject this, but nobody can approve it.${message ? ` ${sentence(message)}` : ''}` : !approve ? ((code && Object.hasOwn(WHY_NOT, code) ? WHY_NOT[code] : message) ?? 'You may not approve this change.') : undefined;
  const tooLong = text.length > MAX_COMMENT ? `At most ${MAX_COMMENT} characters` : undefined;
  return (
    <div className="space-y-3">
      {why && (
        <p className="text-13 [overflow-wrap:anywhere]">
          {why}
          {own && (
            <>
              {' '}
              <span className="text-muted-foreground">Can nobody else approve here?</span>{' '}
              <a href={APPROVAL_DOCS} target="_blank" rel="noopener noreferrer" className="text-primary underline underline-offset-2">
                Who can approve, and how to change that
                <span className="sr-only"> (opens in a new tab)</span>
              </a>
            </>
          )}
        </p>
      )}
      {(approve || reject) && (
        <>
          <FormField label="Comment" error={tooLong ?? (missing && !text ? 'Say why you reject it' : undefined)} hint={approve ? 'Needed to reject. Everybody who can see the change can read it.' : 'Everybody who can see the change can read it.'}>
            {(props) => <Textarea {...props} value={comment} onChange={(e) => setComment(e.target.value)} className="min-h-14 max-w-2xl" />}
          </FormField>
          <div className="flex flex-wrap gap-2">
            {approve && (
              <Button disabled={decide.isPending || decide.isSuccess || !!tooLong} onClick={() => start('approve')}>
                <Check /> {decide.isPending && decide.variables.doing === 'approve' ? 'Approving…' : 'Approve these values'}
              </Button>
            )}
            {reject && (
              <Button variant="outline" disabled={decide.isPending || decide.isSuccess || !!tooLong} onClick={() => start('reject')}>
                <X /> {decide.isPending && decide.variables.doing === 'reject' ? 'Rejecting…' : 'Reject'}
              </Button>
            )}
          </div>
          {approve && <p className="text-xs text-muted-foreground">Sartor applies exactly these values once, in the way shown here. Anything else needs another approval.</p>}
        </>
      )}
      {decide.error && (
        <p role="alert" className="text-13 text-bad [overflow-wrap:anywhere]">
          {decisionProblem(decide.error, decide.variables.doing)}
          {isProblem(decide.error, 'change_differs') && !outdated && ' The server hasn\'t sent it yet. This page shows it as soon as it has it.'}
        </p>
      )}
    </div>
  );
}

/** What is approved, where it goes, who asked, and the decision or the buttons for it. */
export function ApprovalPanel({ change, approval, total, outdated, differences = [], checking, uncheckedBecause, askedAgain, onNewest, onStale }: { change: Change; approval: Approval; /** What it changes for all pods. */ total?: string; /** The server has something else by now, or nothing. */ outdated: boolean; /** What it has instead; empty when that isn't known. */ differences?: Difference[]; /** Not compared with the server yet. */ checking?: boolean; /** Why it couldn't be compared. */ uncheckedBecause?: string; /** It was approved while the page was open, and waits again. */ askedAgain?: boolean; onNewest: () => void; /** Loads the change again. */ onStale: () => unknown }) {
  const client = useQueryClient();
  const { signIn, info } = useServer();
  const me = info?.caller.subject?.id;
  const [failed, setFailed] = useState<{ error: Error; doing: Doing }>();
  const { label, tone, hint } = approvalState(approval.state);
  const pending = approval.state === 'pending';
  const late = !pending && failed && lateDecision(approval, failed.error, failed.doing, me);
  const refreshLists = () => {
    for (const key of ['change', 'changes-all', 'pending-approvals', 'changes-waiting', 'changes', 'audit-events']) client.invalidateQueries({ queryKey: ['v2', key] });
    client.invalidateQueries({ queryKey: ['v2', 'nav-count', 'changes'] });
    client.invalidateQueries({ queryKey: ['attention', 'approvals-waiting'] });
  };
  return (
    <Panel id="approval" title="Approval" note={<Pill tone={tone}>{label}</Pill>}>
      <div className="space-y-5">
        {late && (
          <p role="alert" className={WARNING}>
            {late}
          </p>
        )}
        {askedAgain && pending && (
          <p role="status" className={WARNING}>
            This was approved, but something changed before {isInCluster(approval) ? 'the agent could apply it. Nothing was applied' : 'Sartor could write it. Nothing was written'}, and what is shown now needs another approval.
          </p>
        )}
        {hint && <p className="text-muted-foreground">{hint}</p>}
        {total && <p className="text-13 text-muted-foreground">In total, rounded: {total}</p>}
        <div className="grid grid-cols-1 gap-6 lg:grid-cols-2">
          <ExactValues change={change} />
          <Who change={change} approval={approval} />
        </div>
        <InGit change={change} approval={approval} />
        <Where change={change} approval={approval} />
        <Unknown change={change} />
        {pending && (
          <div className="border-t border-border pt-4">
            {outdated && (
              <div role="alert" className={`mb-3 space-y-2 ${WARNING}`}>
                <p>This changed after the page loaded it. What is shown here is old and can&apos;t be approved any more.{differences.length > 0 && ' This is different now:'}</p>
                {differences.length > 0 && (
                  <ul className="space-y-1 [overflow-wrap:anywhere]">
                    {differences.map((d) => (
                      <li key={d.what}>
                        {visible(d.what)}: {visible(d.before)} <ArrowRight aria-label="is now" className="inline h-3 w-3" /> <span className="font-semibold">{visible(d.after)}</span>
                      </li>
                    ))}
                  </ul>
                )}
                <Button variant="outline" size="sm" onClick={onNewest}>
                  Show it as it is now
                </Button>
              </div>
            )}
            {uncheckedBecause && (
              <div role="alert" className={`mb-3 space-y-2 ${WARNING}`}>
                <p className="[overflow-wrap:anywhere]">This page could not check whether the change is still the same, so nobody can decide here yet: {uncheckedBecause}</p>
                <Button variant="outline" size="sm" onClick={() => void onStale()}>
                  Check again
                </Button>
              </div>
            )}
            {/* Otherwise the server says it, and what helps, where the buttons would be. */}
            {approval.requesterUnknown && !(approval.mayDecide?.code === 'requester_unknown' && approval.mayDecide.message) && (
              <p role="status" className={`mb-3 flex items-start gap-2 ${WARNING}`}>
                <AlertTriangle aria-hidden className="mt-0.5 h-4 w-4 shrink-0" />
                Somebody asked for this change{approval.ruleChanges.length > 0 ? ', or changed a rule behind it,' : ''} with an API key or another credential whose person Sartor doesn&apos;t know.{isTooUnknown(approval) && ' It could be anybody who approves it, so nobody can.'}{approval.mayDecide?.approve && ' It could be you, and nothing keeps you from approving it.'}
              </p>
            )}
            {!signIn && <p className="text-13 text-muted-foreground">Nobody can sign in to this server, so nobody can decide.</p>}
            <fieldset disabled={outdated || checking} className="min-w-0">
              <Decide
                change={change}
                approval={approval}
                me={me}
                outdated={outdated}
                onDecided={refreshLists}
                onFailed={async (error, doing) => {
                  setFailed({ error, doing });
                  refreshLists();
                  await onStale();
                }}
              />
            </fieldset>
          </div>
        )}
      </div>
    </Panel>
  );
}
