import { describe, expect, test } from 'bun:test';
import { forecastTriggerView, triggerPullRequest } from './forecastTrigger';
import type { Schemas } from './v2/client';

type Trigger = Schemas['ForecastTrigger'];

const view = (trigger: Trigger) => forecastTriggerView(trigger);
const live = { url: 'http://sartor-forecast.example.svc/v1/apps/example-api', lastReadAt: '2026-01-08T10:00:00Z', fallback: true, fallbackSupported: true };
const forecast = { pods: 7, reason: 'Forecast', validUntil: '2026-01-09T10:00:00Z' };
const fact = (trigger: Trigger, label: string) => view(trigger).facts.find((f) => f.label === label);

describe('state of the trigger', () => {
  test('in use only while the agent answers with the forecast', () => {
    expect(view({ ...live, state: 'read', answer: forecast })).toMatchObject({ label: 'In use', tone: 'good', reason: undefined, warning: undefined });
    const idle = view({ ...live, state: 'read', answer: { pods: 0, reason: 'ClockWrong' } });
    expect(idle).toMatchObject({ label: 'Read, adds no pods', tone: 'warn' });
    expect(idle.text).not.toContain('also scales');
  });

  test('nothing about reads before the ScaledObject has it', () => {
    for (const state of ['notAdded', 'proposed', 'removed'] as const) expect(view({ ...live, state, answer: forecast }).facts).toEqual([]);
  });

  test('merged, but not in the cluster yet', () => {
    const merged = view({ ...live, state: 'starting', reason: { code: 'NotDeployed', message: '' } as unknown as Schemas['ForecastReason'], fallback: false, answer: forecast });
    expect(merged).toMatchObject({ label: 'Merged, not applied in the cluster yet', tone: 'info', facts: [], warning: undefined });
    expect(merged.reason).toContain('hasn’t applied the merged file yet');
    expect(view({ ...live, state: 'starting' }).label).toBe('Starting');
  });

  test('a state of a newer server stays readable', () => {
    expect(view({ state: 'constructor' as Trigger['state'] })).toMatchObject({ label: 'constructor', tone: 'neutral', text: '' });
  });
});

describe('reason', () => {
  const reason = (code: string, message = '') => view({ state: 'notAdded', reason: { code, message } as Schemas['ForecastReason'] }).reason;

  test('the message of the server, then the own text, then the code', () => {
    expect(reason('NoAddress', 'Turn it on.')).toBe('Turn it on.');
    expect(reason('NoAddress')).toContain('--forecast-bind-address');
    expect(reason('NoKeda')).toBe('KEDA isn’t installed in the cluster.');
    expect(reason('SomethingNew')).toBe('SomethingNew');
    expect(reason('toString')).toBe('toString');
    expect(reason('PullRequestClosed', 'merge request !19 was closed')).toBe('Merge request !19 was closed.');
  });
});

describe('answer', () => {
  test('pods and how long they count', () => {
    expect(fact({ ...live, state: 'read', answer: forecast }, 'The agent answers')).toMatchObject({ value: '7 pods', note: expect.stringMatching(/^at most until .*without a newer forecast$/) });
    expect(fact({ ...live, state: 'read', answer: { pods: 1, reason: 'Forecast' } }, 'The agent answers')).toEqual({ label: 'The agent answers', value: '1 pod', note: undefined });
  });

  test('why it is 0', () => {
    const note = (code: string) => fact({ ...live, state: 'leftOver', answer: { pods: 0, reason: code } }, 'The agent answers')?.note;
    expect(note('Expired')).toBe('the last forecast is too old, so the other triggers decide');
    expect(note('SomethingNew')).toBe('SomethingNew, so the other triggers decide');
  });

  test('never read', () => {
    expect(fact({ state: 'notRead' }, 'Last read by KEDA')).toEqual({ label: 'Last read by KEDA', value: 'Never', note: undefined });
  });
});

const because = (code: string, message = '') => ({ code, message }) as Schemas['ForecastReason'];
const LIVE = ['starting', 'read', 'notRead', 'leftOver'] as const;

describe('fallback', () => {
  const warning = (trigger: Trigger) => view(trigger).warning;

  test('suggests one only when KEDA is known to be new enough', () => {
    for (const state of ['starting', 'read', 'notRead'] as const) {
      expect(warning({ state, fallback: false, fallbackSupported: true })?.detail).toContain('A fallback in the ScaledObject prevents that');
      expect(warning({ state, fallback: false, fallbackSupported: false })?.detail).toContain('Update KEDA to 2.17 or newer before you add one');
      expect(warning({ state, fallback: false })?.detail).toContain('Don’t add one unless KEDA is 2.17 or newer');
    }
    expect(warning({ state: 'leftOver', fallback: false, fallbackSupported: true })?.detail).not.toContain('prevents');
  });

  test('one with an old KEDA can lose pods in every live state', () => {
    for (const state of LIVE) {
      expect(warning({ state, fallback: true, fallbackSupported: false })).toMatchObject({ title: 'Pods that are needed can be lost', severe: true });
      expect(warning({ state, fallback: true, fallbackSupported: true })).toBeUndefined();
      expect(warning({ state, fallbackSupported: false })).toBeUndefined();
    }
  });

  test('one with an unknown KEDA asks for the version, unless the reason says it is too old', () => {
    expect(warning({ state: 'read', fallback: true })).toMatchObject({ title: 'Check the version of KEDA', severe: false });
    expect(warning({ state: 'read', fallback: true, reason: because('KedaTooOld') })?.severe).toBe(true);
  });

  test('before the trigger is live', () => {
    expect(warning({ state: 'proposed', fallback: false, fallbackSupported: true })?.title).toBe('Check the pull request for a fallback');
    expect(warning({ state: 'proposed', fallback: false })?.detail).not.toContain('Check the pull request');
    for (const trigger of [{ state: 'proposed' }, { state: 'starting', reason: because('NotDeployed') }] as const) {
      expect(warning({ ...trigger, fallback: true, fallbackSupported: false })?.title).toBe('Update KEDA before the ScaledObject gets the trigger');
    }
    for (const state of ['notAdded', 'removed'] as const) expect(warning({ state, fallback: false, fallbackSupported: false })).toBeUndefined();
  });
});

describe('KEDA too old', () => {
  test('is never green', () => {
    const read = { state: 'read', answer: forecast } as const;
    for (const more of [{ reason: because('KedaTooOld') }, { fallback: true, fallbackSupported: false }]) {
      expect(view({ ...read, ...more })).toMatchObject({ label: 'In use, but not safe', tone: 'warn' });
    }
    expect(view({ ...read, fallback: false, fallbackSupported: false }).tone).toBe('good');
  });

  test('says what the server says only once', () => {
    const v = view({ state: 'read', fallback: true, fallbackSupported: false, reason: because('KedaTooOld', 'KEDA 2.16.1 scales to it') });
    expect(v).toMatchObject({ reason: undefined, warning: { detail: ': KEDA 2.16.1 scales to it.', severe: true } });
  });

  test('is explained without a message', () => {
    expect(view({ state: 'notAdded', reason: because('KedaTooOld') }).reason).toContain('2.17 or newer');
    expect(view({ state: 'starting', reason: because('KedaTooOld', 'KEDA is 2.16 here') }).reason).toBe('KEDA is 2.16 here.');
  });

  test('notRead with KedaTooOld looks urgent, not like a network problem', () => {
    const v = view({ state: 'notRead', fallback: true, fallbackSupported: false, reason: because('KedaTooOld', 'The ScaledObject has a fallback. KEDA 2.16.1 scales to it') });
    expect(v).toMatchObject({ label: 'Not read, and not safe', tone: 'bad', reason: undefined, warning: { title: 'Pods that are needed can be lost', detail: ': the ScaledObject has a fallback. KEDA 2.16.1 scales to it.', severe: true } });
    expect(v.text).toContain('fallback');
  });

  test('long NeedsApproval and SignalsUnavailable messages are kept in full', () => {
    const longApproval =
      "Take the fallback of the ScaledObject out of Git by hand now, or update KEDA to 2.17 or newer: an older one is in use, and it scales to the fallback as soon as the agent doesn't answer once, however much load there is. A policy requires an approval for changes of this workload, and Sartor can't ask for one for the trigger yet. So it doesn't add, change or take out the trigger or its fallback. Do it in Git by hand, or leave the workload out of the policy";
    const longSignals = 'Take the fallback out of the ScaledObject in Git by hand if KEDA is older than 2.17. Memory kills couldn’t be read right now, so nothing new is written to Git until they can be read again.';
    expect(view({ state: 'read', reason: because('NeedsApproval', longApproval) }).reason).toBe(`${longApproval}.`);
    expect(view({ state: 'read', reason: because('SignalsUnavailable', longSignals) }).reason).toBe(longSignals);
  });
});

describe('left over', () => {
  const left = (code: string, message = '') => view({ state: 'leftOver', reason: because(code, message) });

  test('promises a pull request only when there is or will be one', () => {
    expect(left('RemovalProposed')).toMatchObject({ label: 'Removal waits for the merge', reason: 'The open pull request takes the trigger out.' });
    expect(left('RemovalProposed', 'The open !7 takes the trigger out').reason).toBe('The open !7 takes the trigger out.');
    expect(left('PullRequestClosed').reason).toContain('proposes it again after the cooldown');
    expect(left('NotDeployed')).toMatchObject({ label: 'Removed from Git, not from the cluster yet' });
    for (const code of ['SharedFile', 'NotAnalyzed', 'OpenPullRequest', 'NeedsApproval', 'SignalsUnavailable', 'WriteBackOff', 'Paused', 'Ignored', 'RecommendOnly', 'OptedOut']) {
      const { label, text, reason } = left(code);
      expect(label).toBe('To be removed');
      expect(text).not.toContain('pull request');
      expect(reason).not.toBe(code);
    }
  });

  test('an unsafe fallback under NeedsApproval tells to take it out in Git by hand', () => {
    const v = view({ state: 'read', fallback: true, fallbackSupported: false, reason: because('NeedsApproval') });
    expect(v.warning).toMatchObject({ title: 'Pods that are needed can be lost', severe: true });
    expect(v.warning?.detail).toContain('in Git by hand');
    expect(v.reason).toContain('approval');
  });

  test('what to do under NeedsApproval is not next to a hint about the cluster without a fallback', () => {
    const proposed = (code: string) => view({ state: 'proposed', fallback: false, fallbackSupported: false, reason: because(code, 'Take the fallback out of Git by hand now') }).warning;
    expect(proposed('NeedsApproval')).toBeUndefined();
    expect(proposed('SomethingElse')?.title).toBe('The ScaledObject has no fallback');
  });

  test('a code of a newer server shows its message', () => {
    expect(left('Frozen', 'Changes are frozen').reason).toBe('Changes are frozen.');
  });
});

describe('pull request', () => {
  const pr = (state?: string) => ({ label: 'PR #3', url: 'https://git.example.com/3', state });

  test('closed or merged ones are not waiting for the merge', () => {
    const proposed: Trigger = { state: 'proposed', fallback: false };
    expect(forecastTriggerView(proposed, pr('closed'))).toMatchObject({ label: 'Pull request closed', warning: undefined });
    expect(forecastTriggerView(proposed, pr('merged'))).toMatchObject({ label: 'Merged', warning: undefined });
    expect(view({ ...proposed, reason: because('PullRequestClosed', 'PR #3 was closed') })).toMatchObject({ label: 'Pull request closed', reason: 'PR #3 was closed.', warning: undefined });
  });

  test('is linked only where it is about the trigger', () => {
    const linked = (trigger: Trigger, state?: string) => !!triggerPullRequest(trigger, pr(state));
    expect(linked({ state: 'proposed' }, 'closed')).toBe(true);
    expect(linked({ state: 'proposed', reason: because('PullRequestClosed') }, 'open')).toBe(false);
    expect(linked({ state: 'leftOver', reason: because('RemovalProposed') }, 'open')).toBe(true);
    expect(linked({ state: 'leftOver', reason: because('RemovalProposed') }, 'merged')).toBe(false);
    expect(linked({ state: 'leftOver', reason: because('Paused') }, 'open')).toBe(false);
    expect(linked({ state: 'read', reason: because('KedaTooOld') }, 'open')).toBe(true);
    expect(linked({ state: 'read' }, 'open')).toBe(false);
  });
});

test('removed from Git still shows facts while KEDA recently read it', () => {
  const now = Date.parse('2026-12-31T12:05:00Z');
  const v = forecastTriggerView({ state: 'removed', lastReadAt: '2026-12-31T12:04:00Z', answer: { pods: 3, reason: 'Forecast' }, url: 'http://a/v1/ns/web' }, undefined, now);
  expect(v).toMatchObject({ label: 'Removed from Git, not from the cluster yet', tone: 'warn' });
  expect(v.facts.length).toBe(3);
});

test('a shared file and another reader', () => {
  const v = view({ state: 'read', answer: { pods: 1, reason: 'ReadByAnother' }, reason: because('SharedFile', 'Cluster west shares the file and has no agent') });
  expect(v).toMatchObject({ label: 'Read, adds no pods', reason: 'Cluster west shares the file and has no agent.' });
  expect(v.facts[0]).toEqual({ label: 'The agent answers', value: '1 pod', note: 'the trigger of another ScaledObject reads this forecast, so the other triggers decide' });
});
