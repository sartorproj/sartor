import type { SummaryWarning } from './tailoringDetail';
import { isFiniteNumber, pluralCount, type Tone } from './format';
import { known, reasonText } from './scalingForecast';
import type { Schemas } from './v2/client';

type Trigger = Schemas['ForecastTrigger'];
type State = Trigger['state'];

/** The pull request of the workload. The API has no link of its own for the trigger. */
export interface OpenPullRequest {
  label: string;
  url?: string;
  state?: string;
}

const STATES: Record<State, { label: string; tone: Tone; text: string }> = {
  notAdded: { label: 'Not added', tone: 'neutral', text: 'KEDA doesn’t scale on the forecast yet.' },
  proposed: { label: 'Waits for the merge', tone: 'info', text: 'KEDA doesn’t scale on the forecast before the open pull request is merged.' },
  starting: { label: 'Starting', tone: 'info', text: 'The ScaledObject has the trigger since a moment ago. KEDA should read it within 10 minutes.' },
  read: { label: 'In use', tone: 'good', text: 'KEDA also scales on the forecast. It can only add pods to what the other triggers ask for.' },
  notRead: { label: 'Not read', tone: 'warn', text: 'The ScaledObject has the trigger, but KEDA doesn’t read it.' },
  removed: { label: 'Removed', tone: 'warn', text: 'KEDA doesn’t scale on the forecast. To get the trigger back, choose “Only show it”, wait for the next analysis, and then choose “Let KEDA scale on it” again.' },
  leftOver: { label: 'To be removed', tone: 'warn', text: 'The setting doesn’t let KEDA scale on the forecast any more, so the trigger adds no pods.' },
};

/** `starting` before the cluster has what was merged. */
const NOT_DEPLOYED = { label: 'Merged, not applied in the cluster yet', tone: 'info' as const, text: 'KEDA scales on the forecast once the ScaledObject in the cluster has the trigger.' };

/** `leftOver` by reason, with the text for one without a message. */
const LEAVING: Record<string, { label: string; text: string }> = {
  RemovalProposed: { label: 'Removal waits for the merge', text: 'The open pull request takes the trigger out.' },
  NotDeployed: { label: 'Removed from Git, not from the cluster yet', text: 'The trigger goes away once the change is deployed.' },
  PullRequestClosed: { label: 'Removal closed', text: 'The pull request that takes the trigger out was closed without merging it. Sartor proposes it again after the cooldown.' },
};

/** For a reason without a message. */
const REASONS: Record<string, string> = {
  ForecastNotReady: 'The forecast hasn’t passed all checks yet.',
  NotReady: 'The forecast hasn’t passed all checks yet.',
  NoAddress: 'The agent of the cluster doesn’t offer forecasts to KEDA. Start it with --forecast-bind-address.',
  AgentTooOld: 'The agent of the cluster is too old.',
  WriteBackOff: 'Sartor doesn’t write to Git.',
  NotInGit: 'The ScaledObject wasn’t found in Git.',
  NotEditable: 'Sartor can’t change the file with the ScaledObject.',
  SharedFile: 'Other workloads use the same file.',
  PullRequestClosed: 'The pull request with the trigger was closed without merging it.',
  OpenPullRequest: 'Another pull request of the workload has to be merged or closed first.',
  NotAnalyzed: 'The next analysis takes care of the trigger.',
  NeedsApproval: 'A policy requires an approval for changes of this workload, and Sartor can’t ask for one for the trigger yet, so it doesn’t add, change or take out the trigger or its fallback. Do it in Git by hand, or leave the workload out of the policy.',
  SignalsUnavailable: 'Memory kills couldn’t be read right now, so nothing new is written to Git until they can be read again.',
  Paused: 'The Tailoring is paused, so the trigger stays as it is.',
  Ignored: 'The last pull request has the label sartor-ignore, so Sartor opens no other one.',
  RecommendOnly: 'Sartor only recommends for this workload and opens no pull requests.',
  OptedOut: 'The workload is opted out of pull requests.',
  ModeOff: 'The setting doesn’t let KEDA scale on the forecast.',
  RemovedByHand: 'The ScaledObject doesn’t have the trigger any more.',
  NotDeployed: 'The tool that deploys the workload hasn’t applied the merged file yet.',
  KedaTooOld: 'With KEDA before 2.17, Sartor doesn’t add a fallback, and doesn’t add the trigger to a ScaledObject that already has one. Update KEDA to 2.17 or newer.',
  NeverRead: 'KEDA hasn’t read the trigger yet. Check its address, the service of the agent, and the network rules between KEDA and the agent.',
  NotReadAnyMore: 'KEDA hasn’t read the trigger for more than 10 minutes. Check its address, the service of the agent, and the network rules between KEDA and the agent.',
};

/** Why the agent answers 1, leaving the decision to the other triggers. */
const NO_PODS: Record<string, string> = {
  NotReceived: 'the agent has no forecast from the server yet',
  Expired: 'the last forecast is too old',
  Off: 'the setting doesn’t let KEDA scale on it',
  NotAccurate: 'the forecast isn’t good enough at the moment',
  TargetChanged: 'the target or the request changed since the forecast was made',
  ClockWrong: 'the clocks of the server and the agent are more than 15 minutes apart',
  ReadByAnother: 'the trigger of another ScaledObject reads this forecast',
};

/** The states in which the ScaledObject in the cluster has the trigger. */
const IN_CLUSTER: ReadonlySet<string> = new Set<State>(['starting', 'read', 'notRead', 'leftOver']);

/** A message of the server as a sentence; some start with "merge request !7". */
const ended = (message: string) => message.replace(/^(merge|pull) request/, (m) => m[0].toUpperCase() + m.slice(1)).replace(/[^.!?]$/, '$&.');

const notDeployed = ({ state, reason }: Trigger) => state === 'starting' && reason?.code === 'NotDeployed';

const at = (time: string) => new Date(time).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });

function answerText({ pods, reason, validUntil }: NonNullable<Trigger['answer']>): { value: string; note?: string } {
  const until = validUntil && `at most until ${at(validUntil)} without a newer forecast`;
  if (reason === 'Forecast') return { value: pluralCount(pods, 'pod'), note: until };
  return { value: pluralCount(pods, 'pod'), note: `${known(NO_PODS, reason) ?? reason}, so the other triggers decide` };
}

const RECENT_READ_MS = 10 * 60 * 1000;

/** Taken out of Git, while the cluster still has it. */
const stillRead = ({ state, lastReadAt }: Trigger, now: number) => state === 'removed' && !!lastReadAt && now - Date.parse(lastReadAt) < RECENT_READ_MS;

const closedBefore = ({ state, reason }: Trigger, pullRequest?: OpenPullRequest) => state === 'proposed' && (pullRequest?.state === 'closed' || reason?.code === 'PullRequestClosed');

/** KEDA before 2.17 scales to the fallback after one failed read. */
const losesPods = ({ fallback, fallbackSupported, reason }: Trigger) => fallback === true && (fallbackSupported === false || (fallbackSupported === undefined && reason?.code === 'KedaTooOld'));

/** The server's message about a live trigger next to a fallback, which the warning shows instead of the reason. */
const explainsFallback = (trigger: Trigger) =>
  (trigger.state === 'starting' || trigger.state === 'read' || trigger.state === 'notRead') &&
  losesPods(trigger) &&
  trigger.reason?.code === 'KedaTooOld' &&
  !!trigger.reason.message;

const OLD_KEDA = 'KEDA before 2.17 scales to the fallback after a single failed read, however much load there is';

function fallbackWarning(trigger: Trigger, live: boolean, pullRequest?: OpenPullRequest): SummaryWarning | undefined {
  const { state, fallback, fallbackSupported } = trigger;
  const coming = notDeployed(trigger) || (state === 'proposed' && (pullRequest?.state ?? 'open') === 'open' && !closedBefore(trigger, pullRequest));
  if (fallback === undefined || !(live || coming)) return undefined;
  const warning = (title: string, detail: string, severe = false): SummaryWarning => ({ key: 'fallback', title, detail: `: ${detail}`, severe });
  if (losesPods(trigger)) {
    if (live && explainsFallback(trigger)) return warning('Pods that are needed can be lost', ended(trigger.reason!.message).replace(/^The /, 'the '), true);
    if (live && trigger.reason?.code === 'NeedsApproval') {
      return warning('Pods that are needed can be lost', `${OLD_KEDA}. Update KEDA to 2.17 or newer, or take the fallback out of the ScaledObject in Git by hand. Sartor doesn’t do it while approvals are required.`, true);
    }
    return live
      ? warning('Pods that are needed can be lost', `${OLD_KEDA}. Update KEDA to 2.17 or newer, or take the fallback out of the ScaledObject.`, true)
      : warning('Update KEDA before the ScaledObject gets the trigger', `it has a fallback, and ${OLD_KEDA}. Pods that are needed can then be lost.`, true);
  }
  if (fallback) {
    return fallbackSupported === undefined ? warning('Check the version of KEDA', `the ScaledObject has a fallback, and ${OLD_KEDA}. Pods that are needed can then be lost.`) : undefined;
  }
  // The merged file can have a fallback that the cluster doesn't have yet.
  if (notDeployed(trigger)) return undefined;
  // Then the server says what to do about the fallback, which the open pull request can have.
  if (state === 'proposed' && fallbackSupported === false && trigger.reason?.code === 'NeedsApproval') return undefined;
  const without = 'while the agent is down, KEDA removes no pods.';
  if (state === 'leftOver' || state === 'removed') return warning('The ScaledObject has no fallback', 'until the trigger is gone, KEDA removes no pods while the agent is down.');
  if (fallbackSupported) {
    return state === 'proposed'
      ? warning('Check the pull request for a fallback', `the ScaledObject has none now. Without one, ${without} Sartor doesn’t add one to Helm values.`)
      : warning('The ScaledObject has no fallback', `${without} A fallback in the ScaledObject prevents that.`);
  }
  return warning('The ScaledObject has no fallback', `${without} ${fallbackSupported === false ? 'Update KEDA to 2.17 or newer before you add one' : 'Don’t add one unless KEDA is 2.17 or newer'}: ${OLD_KEDA}.`);
}

export interface ForecastTriggerView {
  label: string;
  tone: Tone;
  text: string;
  reason?: string;
  facts: Array<{ label: string; value: string; note?: string; mono?: boolean }>;
  warning?: SummaryWarning;
}

function headOf(trigger: Trigger, pullRequest: OpenPullRequest | undefined, now: number): { label: string; tone: Tone; text: string } {
  const { state, reason, answer } = trigger;
  if (notDeployed(trigger)) return NOT_DEPLOYED;
  if (closedBefore(trigger, pullRequest)) {
    return { label: 'Pull request closed', tone: 'neutral', text: `KEDA doesn’t scale on the forecast.${reason ? '' : ' The pull request with the trigger was closed without merging it.'}` };
  }
  if (state === 'proposed' && pullRequest?.state === 'merged') return { label: 'Merged', tone: 'info', text: 'The next analysis checks whether the ScaledObject in the cluster has the trigger.' };
  if (stillRead(trigger, now)) return { label: 'Removed from Git, not from the cluster yet', tone: 'warn', text: 'The trigger was taken out of Git, but the cluster still has it. KEDA goes on reading it until the change is deployed.' };
  // KEDA can read the trigger and still get nothing from it.
  if (state === 'read' && answer && answer.reason !== 'Forecast') return { label: 'Read, adds no pods', tone: 'warn', text: 'KEDA reads the forecast, but it adds no pods now. The other triggers go on as before.' };
  if (state === 'read' && (losesPods(trigger) || reason?.code === 'KedaTooOld')) return { ...STATES.read, label: 'In use, but not safe', tone: 'warn' };
  if (state === 'notRead' && (losesPods(trigger) || reason?.code === 'KedaTooOld')) {
    return { label: 'Not read, and not safe', tone: 'bad', text: 'The ScaledObject has the trigger, and KEDA doesn’t read it. With a fallback and KEDA before 2.17, that can scale the workload down to the fallback.' };
  }
  const leaving = state === 'leftOver' && reason ? known(LEAVING, reason.code) : undefined;
  return { ...(known(STATES, state) ?? { label: state, tone: 'neutral', text: '' }), ...(leaving && { label: leaving.label }) };
}

function reasonOf({ state, reason }: Trigger): string | undefined {
  if (!reason) return undefined;
  if (reason.message) return ended(reason.message);
  const leaving = state === 'leftOver' ? known(LEAVING, reason.code)?.text : undefined;
  return leaving ?? known(REASONS, reason.code) ?? reasonText(reason);
}

/** The pull request of the workload, when it is the one about the trigger. */
export function triggerPullRequest(trigger: Trigger, pullRequest?: OpenPullRequest): OpenPullRequest | undefined {
  const { state, reason } = trigger;
  const open = (pullRequest?.state ?? 'open') === 'open';
  // A newer one that is open doesn't have to be the one that was closed.
  if (state === 'proposed') return open && closedBefore(trigger, pullRequest) ? undefined : pullRequest;
  if (!open) return undefined;
  if (state === 'leftOver') return !reason || reason.code === 'RemovalProposed' || reason.code === 'OpenPullRequest' ? pullRequest : undefined;
  return IN_CLUSTER.has(state) && reason?.code === 'KedaTooOld' ? pullRequest : undefined;
}

export function forecastTriggerView(trigger: Trigger, pullRequest?: OpenPullRequest, now = Date.now()): ForecastTriggerView {
  const { state, url, lastReadAt, answer } = trigger;
  const live = (IN_CLUSTER.has(state) && !notDeployed(trigger)) || stillRead(trigger, now);
  const facts: ForecastTriggerView['facts'] = [];
  if (live) {
    if (answer && isFiniteNumber(answer.pods)) facts.push({ label: 'The agent answers', ...answerText(answer) });
    facts.push({ label: 'Last read by KEDA', value: lastReadAt ? at(lastReadAt) : 'Never', note: lastReadAt && 'up to 5 minutes late' });
    if (url) facts.push({ label: 'Address in the cluster', value: url, mono: true });
  }
  return { ...headOf(trigger, pullRequest, now), reason: explainsFallback(trigger) ? undefined : reasonOf(trigger), facts, warning: fallbackWarning(trigger, live, pullRequest) };
}
