import { describe, expect, test } from 'bun:test';
import { mayResumeChanges, mayStopChanges } from './access';
import { agentIsAsked, brakeFor, brakeNote, canApply, differsFromGit, hasApplying, hasEarlierValues, isHeldUp, isUndoable, lessMemory, liveText, namespaceState, newPodsTexts, noticePods, placeOf, resizeText, stageOf, stageOfChange } from './applying';
import { changePhase } from './changePhase';
import { blocksOf } from './effective';
import { when } from './format';
import { OVERRIDE_FIELDS } from './overrides';
import { parseDrafts, SETTING_FIELDS, usedFields } from './sizing';
import type { Schemas } from './v2/client';
import { agent, change, cluster, serverInfo } from './v2/testFixtures';

type Applied = Schemas['ChangeApplied'];
type Namespace = Schemas['ApplyingNamespace'];
type Brake = Schemas['Brake'];
type Entry = Namespace['changes'][number];

const AT = '2026-01-02T10:00:00Z';
const PERSON: Schemas['AuditActor'] = { kind: 'person', name: 'Sam' };
const applied = (phase: string, over: Partial<Applied> = {}) => change({ applyWith: 'agent', phase: 'merged', applied: { phase, over: false, ...over } });
const namespace = (over: Partial<Namespace> = {}): Namespace => ({ name: 'shop', stopped: false, stoppedInCluster: false, paused: false, pausedByAgent: false, notices: [], changes: [], ...over });
const brake = (level: Brake['level'], over: Partial<Brake> = {}): Brake => ({ id: 'brk_1', level, by: PERSON, at: AT, ...over });
const entry = (phase: string, over: Partial<Entry> = {}): Entry => ({ id: 'chg_1', workload: change({}).workload, phase, active: true, known: true, ...over });
const undo = { requestedAt: AT, requestedBy: PERSON, onlyMore: false, message: '' };

describe('changes that an agent applies', () => {
  test('only agents that say so can do it', () => {
    expect(canApply(cluster('a'))).toBe(false);
    expect(canApply(cluster('a', { agent: agent('connected', { capabilities: ['other/v1'] }) }))).toBe(false);
    expect(canApply(cluster('a', { agent: agent('connected', { capabilities: ['apply/v1'] }) }))).toBe(true);
  });

  test('what the cluster can do with running pods, and whether the agent may', () => {
    const text = (inPlaceResize?: Schemas['Agent']['inPlaceResize'], ...capabilities: string[]) => resizeText(agent('connected', { inPlaceResize, capabilities }));
    expect(text()).toBeUndefined();
    expect(text('none', 'apply/v1')).toEqual({ value: 'Not supported', note: 'changes go through Git' });
    expect(text('runningPods')).toEqual({ value: 'Supported', note: 'not turned on in the agent' });
    expect(text('allPods', 'apply/v1')).toEqual({ value: 'Supported, also for new pods', note: 'the agent may apply changes' });
    expect(text('constructor' as 'none')!.value).toBe('constructor');
  });

  test('without an approval only where the agent applies the changes, and an override can only forbid it', () => {
    const fields = SETTING_FIELDS.filter((f) => f.path.startsWith('apply'));
    expect(parseDrafts(fields, { applyWith: 'agent', applyAutomatically: 'true' }, {})).toEqual({ value: { applyWith: 'agent', applyAutomatically: true }, errors: {} });
    expect(parseDrafts(fields, { applyWith: 'pullRequest', applyAutomatically: 'true' }, {}).errors).toEqual({ applyAutomatically: 'Only when the agent applies the changes' });
    expect(parseDrafts(fields, { applyAutomatically: 'false' }, {}).errors).toEqual({});
    expect(OVERRIDE_FIELDS.find((f) => f.path === 'applyAutomatically')!.options).toEqual([{ value: 'false', label: 'No, somebody approves each change' }]);
  });

  test('what an agent left stays visible when it may not apply changes any more', () => {
    expect(hasApplying(cluster('a'))).toBe(false);
    expect(hasApplying(cluster('a', { changesWithoutGit: true, agent: agent('connected') }))).toBe(true);
    expect(hasApplying(cluster('a', { agent: agent('connected', { capabilities: ['apply/v1'] }) }))).toBe(true);
  });

  test('how many pods have the values', () => {
    expect(liveText(undefined)).toBeUndefined();
    expect(liveText({ over: false, phase: 'Waiting' })).toBeUndefined();
    expect(liveText({ over: false, live: 0, wanted: 0, phase: 'Waiting' })).toBe('No pod runs now');
    expect(liveText({ over: false, live: 0, wanted: 1 })).toBe('0 of 1 pod has the values');
    expect(liveText({ over: false, live: 7, wanted: 10 })).toBe('7 of 10 pods have the values');
    expect(liveText({ over: false, live: 7, wanted: 10, phase: 'Undoing' }, {})).toBe('7 of 10 pods have the old values again');
    const undo = { requestedBy: { kind: 'system', name: 'sartor' }, requestedAt: AT, sentAt: AT, message: '', onlyMore: true } as const;
    expect(liveText({ over: false, live: 2, wanted: 3, phase: 'Undone', since: AT, undo })).toBe(`2 of 3 pods had at least what they had before on ${when(AT)}`);
    expect(liveText({ over: false, live: 1, wanted: 1, phase: 'Undone', since: AT, undo })).toBe(`1 of 1 pod had at least what it had before on ${when(AT)}`);
    expect(liveText({ over: false, live: 3, wanted: 3, phase: 'Done', since: AT })).toBe(`3 of 3 pods had the values on ${when(AT)}`);
    expect(liveText({ over: false, live: 0, wanted: 0, phase: 'Done', since: AT })).toBe(`No pod ran on ${when(AT)}`);
  });

  test('no number of pods before the agent has counted them in this phase', () => {
    const undo = { requestedBy: { kind: 'person', name: 'Sam' }, requestedAt: AT, sentAt: AT, message: '', onlyMore: false } as const;
    const live = (phase: string, live: number, more: Partial<Schemas['ChangeApplied']> = {}, place?: Parameters<typeof liveText>[1]) => liveText({ over: false, phase, since: AT, live, wanted: 3, ...more }, place);
    expect(live('Checking', 0, { wanted: 0 }, {})).toBeUndefined();
    expect(live('Checking', 2, {}, {})).toBeUndefined();
    expect(live('Failed', 2, {}, {})).toBeUndefined();
    expect(live('Done', 3, { since: undefined }, {})).toBeUndefined();
    // It never began, or its pods have the values of a newer change.
    for (const phase of ['Failed', 'Undone', 'Superseded']) expect(live(phase, 0, { wanted: 0 }, {})).toBeUndefined();

    expect(live('Undoing', 2, { undo }, {})).toBe('2 of 3 pods have the old values again');
    expect(live('Undoing', 2, { undo: { ...undo, sentAt: undefined } }, {})).toBeUndefined();
    expect(live('Undoing', 2, { undo: { ...undo, sentAt: undefined, error: 'busy' } }, {})).toBeUndefined();
    expect(live('Undoing', 2, { undo }, { undoWaits: 'stopped' })).toBeUndefined();
    expect(live('Undoing', 2, { undo }, { undoWaits: 'cannotApply' })).toBeUndefined();
    expect(live('Undoing', 2, { undo })).toBeUndefined();
    expect(live('Undoing', 3, { undo }, {})).toBeUndefined();

    expect(live('Undone', 3, { undo }, { undoWaits: 'stopped' })).toBe(`3 of 3 pods had the old values again on ${when(AT)}`);
    // Somebody undoes the rest of what Sartor left.
    const partly = { entry: entry('Undone') };
    expect(live('Undone', 3, { undo: { ...undo, onlyMore: true } }, partly)).toBe(`3 of 3 pods had at least what they had before on ${when(AT)}`);
    expect(live('Undone', 3, { undo: { ...undo, sentAt: undefined } }, partly)).toBeUndefined();
    expect(live('Undone', 3, { undo }, partly)).toBeUndefined();
  });

  test('stages of a newer agent keep their name', () => {
    expect(stageOf('First').label).toBe('Trying one pod');
    expect(stageOf(undefined).label).toBe('Sent to the agent');
    for (const name of ['Someday', 'constructor']) expect(stageOf(name)).toMatchObject({ label: name, tone: 'neutral' });
  });

  test('which pods a notice is about', () => {
    const notice = (over: object) => ({ reason: 'NoRoom', message: '', ...over });
    expect(noticePods(notice({}))).toBeUndefined();
    expect(noticePods(notice({ count: 1 }))).toBe('1 pod');
    expect(noticePods(notice({ pods: ['a', 'b'] }))).toBe('a, b');
    expect(noticePods(notice({ pods: ['a', 'b'], count: 7 }))).toBe('a, b and 5 more');
  });

  test('what can be undone', () => {
    for (const phase of ['Checking', 'First', 'Batches', 'Waiting', 'Watching', 'Done']) expect(isUndoable(applied(phase))).toBe(true);
    for (const phase of ['Undoing', 'Undone', 'Superseded']) expect(isUndoable(applied(phase))).toBe(false);
    expect(isUndoable(applied('Failed', { reason: 'FirstPodUnhealthy' }))).toBe(true);
    expect(isUndoable(applied('Failed', { reason: 'Refused', over: true }))).toBe(false);
    expect(isUndoable(applied('Done', { over: true }))).toBe(false);
    expect(isUndoable({ ...applied('Done'), applyWith: 'pullRequest' })).toBe(false);
    expect(isUndoable({ ...applied('Done'), phase: 'undone' })).toBe(false);
    expect(isUndoable({ ...applied('Done'), applied: undefined })).toBe(false);
  });

  test('an annotation holds a change up until it is over', () => {
    expect(isHeldUp({ over: false, phase: 'Batches', reason: 'OptedOut' })).toBe(true);
    expect(isHeldUp({ over: true, phase: 'Undone', reason: 'OptedOut' })).toBe(false);
    expect(isHeldUp({ over: false, phase: 'Batches' })).toBe(false);
    expect(isUndoable(applied('Batches', { reason: 'OptedOut' }))).toBe(true);
  });

  test('an undo can be asked for again once Sartor stopped asking the agent, and while only Sartor itself wants it', () => {
    expect(isUndoable(applied('Done', { undo }))).toBe(false);
    expect(isUndoable(applied('Done', { undo: { ...undo, error: 'busy' } }))).toBe(false);
    expect(isUndoable(applied('Done', { undo: { ...undo, error: 'busy', sentAt: AT } }))).toBe(true);
    expect(isUndoable(applied('Done', { undo: { ...undo, error: 'busy', onlyMore: true } }))).toBe(true);
  });

  test("the rest of what Sartor's own undo left can be undone, once", () => {
    const own = { ...undo, onlyMore: true };
    const left = (over: Partial<Applied> = {}) => ({ ...applied('Undone', { undo: own, ...over }), phase: 'undone' as const });
    expect(isUndoable(left(), entry('Undone'))).toBe(true);
    expect(isUndoable(left(), entry('Undone', { active: false }))).toBe(false);
    expect(isUndoable(left())).toBe(false);
    expect(stageOfChange(left().applied!, entry('Undone')).label).toBe('Partly undone');
    expect(isUndoable(left({ undo }), entry('Undone'))).toBe(false);
    expect(stageOfChange(left({ undo }).applied!, entry('Undone')).label).toBe('Being undone');
    expect(isUndoable(left({ undo: { ...undo, error: 'busy' } }), entry('Undone'))).toBe(false);
    expect(isUndoable(left({ undo: { ...undo, error: 'busy', sentAt: AT } }), entry('Undone'))).toBe(true);
  });

  test('Git also differs after half an undo, but neither while changes are stopped nor for the values of a change before', () => {
    const differs = (e: Entry, stopped = false) => differsFromGit(applied(e.phase), { entry: e, stopped });
    expect(differs(entry('Undone'))).toBe(true);
    expect(differs(entry('Done'))).toBe(true);
    expect(differs(entry('Done'), true)).toBe(false);
    expect(differs(entry('Undone', { active: false }))).toBe(false);
    for (const phase of ['Checking', 'First', 'Failed']) {
      expect(differs(entry(phase))).toBe(false);
      expect(hasEarlierValues({ entry: entry(phase), stopped: false })).toBe(true);
      expect(hasEarlierValues({ entry: entry(phase), stopped: true })).toBe(false);
      expect(hasEarlierValues({ entry: entry(phase, { active: false }), stopped: false })).toBe(false);
    }
  });

  test('what new pods get, for each container', () => {
    expect(newPodsTexts(entry('Undone', { newPods: { app: { requests: { cpu: '200m', memory: '512Mi' }, limits: { memory: '1Gi' } }, proxy: { requests: { cpu: '50m' } } } }))).toEqual([
      'app: CPU request 200m, Memory request 512Mi, Memory limit 1Gi',
      'proxy: CPU request 50m',
    ]);
    expect(newPodsTexts(entry('Undone'))).toEqual([]);
  });

  test('less memory, which is not tried first', () => {
    const less = (before: object, written: object) => {
      const { some, only } = lessMemory({ before: [{ name: 'app', ...before }], written: [{ name: 'app', ...written }] });
      return [some, only];
    };
    const requests = (cpu: string, memory: string) => ({ requests: { cpu, memory } });
    expect(less(requests('1', '1Gi'), requests('1', '512Mi'))).toEqual([true, true]);
    expect(less(requests('1', '1Gi'), requests('1000m', '512Mi'))).toEqual([true, false]);
    expect(less(requests('1', '1Gi'), requests('500m', '512Mi'))).toEqual([true, false]);
    expect(less(requests('1', '1Gi'), requests('500m', '2Gi'))).toEqual([false, false]);
    expect(less(requests('1', '1Gi'), { requests: { cpu: '500m' } })).toEqual([false, false]);
    expect(less({}, { limits: { memory: '1Gi' } })).toEqual([true, true]);
    expect(less({}, requests('1', '1Gi'))).toEqual([false, false]);
  });

  test('Git differs once new pods get the values, and no longer after an undo', () => {
    expect(['Checking', 'First', 'Batches', 'Waiting', 'Watching', 'Done', 'Undoing', 'Failed'].filter((p) => differsFromGit(applied(p)))).toEqual(['Batches', 'Waiting', 'Watching', 'Done']);
  });

  test('nothing is called merged, because there is no pull request', () => {
    expect(changePhase('merged').label).toBe('Merged');
    expect(changePhase('merged', true)).toMatchObject({ label: 'For new pods', hint: 'New pods get the new values' });
    expect(changePhase('verified', true)).toEqual(changePhase('verified'));
  });
});

describe('pauses and stops', () => {
  const label = (n: Partial<Namespace>, ...brakes: Brake[]) => namespaceState(namespace(n), brakes).label;

  test('a stop counts more than a pause, and one for the cluster counts everywhere', () => {
    const [pause, stop] = [brake('pause', { namespace: 'shop' }), brake('stop')];
    expect(brakeFor([pause, stop], 'shop')).toBe(stop);
    expect(brakeFor([pause], 'shop')).toBe(pause);
    expect(brakeFor([pause], 'other')).toBeUndefined();
    expect(brakeFor([pause, stop])).toBe(stop);
  });

  test('says what was asked for, and only calls it done when the agent says so', () => {
    expect(label({})).toBe('On');
    expect(label({}, brake('pause'))).toBe('Pauses soon');
    expect(label({ paused: true }, brake('pause'))).toBe('Paused');
    expect(label({}, brake('stop'))).toBe('Stops soon');
    expect(label({ paused: true }, brake('stop'))).toBe('Stops soon');
    expect(label({ stopped: true }, brake('stop'))).toBe('Stopped');
    expect(label({ stopped: true })).toBe('Goes on soon');
    expect(label({ paused: true })).toBe('Goes on soon');
  });

  test('who can end it', () => {
    const ends = (n: Partial<Namespace>, ...brakes: Brake[]) => namespaceState(namespace(n), brakes).ends;
    expect(ends({ paused: true }, brake('pause', { namespace: 'shop' }))).toBe('namespace');
    expect(ends({ paused: true }, brake('pause'))).toBe('cluster');
    expect(ends({ paused: true, pausedByAgent: true })).toBe('namespace');
    expect(ends({ stopped: true, stoppedInCluster: true }, brake('stop'))).toBe('kubectl');
    const own = (level: Brake['level']) => brake(level, { namespace: 'shop' });
    expect(ends({ stopped: true }, own('pause'), brake('stop'))).toBe('cluster');
    expect(ends({ stopped: true }, own('stop'), brake('stop'))).toBe('cluster');
    expect(ends({ stopped: true }, own('stop'), brake('pause'))).toBe('namespace');
    expect(ends({ paused: true, pausedByAgent: true }, brake('pause'))).toBe('cluster');
  });

  test('when an undo waits', () => {
    const waits = (n: Partial<Namespace>, brakes: Brake[] = [], can = true) => placeOf({ cluster: 'a', canApply: can, brakes, namespaces: [namespace(n)] }, 'shop').undoWaits;
    expect(waits({})).toBeUndefined();
    expect(waits({ paused: true }, [brake('pause')])).toBeUndefined();
    expect(waits({ stopped: true }, [brake('stop')])).toBe('stopped');
    expect(waits({}, [brake('stop')])).toBe('stopped');
    expect(waits({ stopped: true, stoppedInCluster: true })).toBe('stopped');
    expect(waits({}, [], false)).toBe('cannotApply');
    expect(placeOf({ cluster: 'a', canApply: true, brakes: [brake('stop')], namespaces: [] }, 'shop', 'chg_1')).toMatchObject({ entry: undefined, stopped: false, undoWaits: 'stopped', state: { label: 'Stops soon' } });
  });

  test('whether the agent knows', () => {
    expect(brakeNote(brake('stop'))).toContain("wasn't told yet");
    expect(brakeNote(brake('stop', { sentAt: AT }))).toBeUndefined();
    expect(brakeNote(brake('stop', { error: 'no right to patch' }))).toBe("The agent didn't do it: no right to patch.");
  });

  test('the agent is asked more often while it has something to do', () => {
    const asked = (n: Partial<Namespace>, brakes: Brake[] = [], canApply = true) => agentIsAsked({ cluster: 'a', canApply, brakes, namespaces: [namespace(n)] });
    const told = brake('stop', { sentAt: AT });
    expect(asked({})).toBe(false);
    expect(asked({ stopped: true }, [told])).toBe(false);
    expect(asked({}, [told])).toBe(true);
    expect(asked({ stopped: true })).toBe(true);
    expect(asked({ stopped: true }, [brake('stop')])).toBe(true);
    expect(asked({ stopped: true }, [brake('stop', { error: 'no right to patch' })])).toBe(false);
    expect(asked({}, [told], false)).toBe(false);
  });

  test('operators and approvers stop, only admins let it go on, and a whole cluster needs a role for all of it', () => {
    const as = (role: 'viewer' | 'operator' | 'approver' | 'admin', scope: object = {}) =>
      serverInfo({ caller: { role: role === 'approver' ? 'viewer' : role, authenticated: true, grants: [{ role, ...scope }] } as Schemas['ServerInfo']['caller'] });
    const here = { cluster: 'a', namespace: 'shop' };
    expect(['viewer', 'operator', 'approver', 'admin'].map((r) => mayStopChanges(as(r as 'viewer'), here))).toEqual([false, true, true, true]);
    expect(['viewer', 'operator', 'approver', 'admin'].map((r) => mayResumeChanges(as(r as 'viewer'), here))).toEqual([false, false, false, true]);
    const limited = as('admin', { namespaces: ['shop'] });
    expect(mayStopChanges(limited, here)).toBe(true);
    expect(mayStopChanges(limited, { cluster: 'a' })).toBe(false);
    expect(mayResumeChanges(limited, { cluster: 'a' })).toBe(false);
  });
});

describe('settings', () => {
  test('are left out without an agent that applies changes, unless they are set', () => {
    const has = (applies: boolean, drafts = {}) => usedFields(SETTING_FIELDS, applies, drafts).some((f) => f.path === 'applyWith');
    expect([has(false), has(true), has(false, { applyWith: 'agent' })]).toEqual([false, true, true]);
  });

  test('an override can only choose a pull request', () => {
    expect(OVERRIDE_FIELDS.find((f) => f.path === 'applyWith')?.options?.map((o) => o.value)).toEqual(['pullRequest']);
  });

  test('every reason against changes without Git says why and what helps', () => {
    for (const code of ['signInRequired', 'noApprover', 'agentCannotApply', 'kindNotSupported', 'kubernetesTooOld', 'changesPaused', 'changesStopped', 'writesDisabled']) {
      const [block] = blocksOf([{ code, message: 'x' }], false);
      expect([code, !!block.why, !!block.help]).toEqual([code, true, true]);
    }
    // What helps depends on who asked, so only the server knows it.
    expect(blocksOf([{ code: 'requesterUnknown', message: 'Sign in and save the policy again' }], false)[0]).toMatchObject({ why: '', message: 'Sign in and save the policy again' });
  });
});
