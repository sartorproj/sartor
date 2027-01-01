import { expect, test } from 'bun:test';
import { drainingMissing, drainProblem, drainState, formErrors, formOf, gitFixText, isMoving, isOtherPlan, isStranded, minutes, settingsOf, uncordonCommand, type Drain, type Draining } from './draining';
import { ProblemError } from './v2/client';
import { serverInfo } from './v2/testFixtures';

const AT = '2026-01-05T12:00:00Z';
const drain = (over: Partial<Drain> = {}): Drain => ({
  id: 'd1',
  node: 'example-node',
  state: 'planned',
  dryRun: false,
  plan: { node: 'example-node', nodeUID: 'u', collectedAt: AT, evict: [], stay: [], blockers: [] },
  plannedAt: AT,
  checkedAt: AT,
  approval: { state: 'pending', digest: 'one', requestedAt: AT, expiresAt: AT, requesterUnknown: false, allowSelf: false },
  ...over,
});
const draining = (over: Partial<Draining> = {}): Draining => ({
  cluster: 'example-cluster',
  canDrain: true,
  connected: true,
  canStart: true,
  settings: { mode: 'on', maxNodesPerDay: 3, readyTimeoutSeconds: 600, removalTimeoutSeconds: 1800, allowSelfApproval: false },
  search: { nodes: 0, blocked: [] },
  last: [],
  ...over,
});
const progress: NonNullable<Drain['progress']> = { phase: 'evicting', message: '', startedAt: AT, updatedAt: AT, pods: [] };

test('a server that says nothing about it can’t empty nodes', () => {
  expect(drainingMissing(serverInfo({ features: ['alerts'] }))).toContain('newer version');
  expect(drainingMissing(serverInfo({ features: ['draining'], missing: [{ feature: 'draining', reason: 'No agents.' }] }))).toBe('No agents.');
  expect(drainingMissing(serverInfo({ features: ['draining'] }))).toBeUndefined();
});

test('the state never claims more than is known', () => {
  const label = (over: Partial<Drain>) => drainState(drain(over)).label;
  expect(label({})).toBe('Waits for an approval');
  expect(label({ dryRun: true, approval: undefined })).toBe('Only shown');
  expect(label({ approval: undefined })).toBe('Is planned again');
  expect(label({ state: 'starting' })).toBe('Asks the agent to begin');
  expect(label({ state: 'running', progress })).toBe('Evicts pods');
  expect(label({ state: 'running', progress, stop: { by: { kind: 'person', name: 'Sam Rivera' }, at: AT } })).toBe('Is asked to stop');
  expect(label({ state: 'running', progress: { ...progress, phase: 'rollingBack' }, stop: { by: { kind: 'person', name: 'Sam Rivera' }, at: AT } })).toBe('Rolls back');
  expect(label({ state: 'ended' })).toBe('End not known');
  expect(label({ state: 'ended', result: 'removed' })).toBe('Node removed');
  expect(label({ state: 'ended', result: 'removed', reason: 'notReady' })).toBe('Node removed, pods not ready');
  expect(label({ state: 'ended', result: 'toString' })).toBe('toString');
});

test('another plan is never shown in place of the one that is being read', () => {
  const shown = drain();
  expect(isOtherPlan(shown, drain({ checkedAt: '2026-01-05T12:05:00Z' }))).toBe(false);
  expect(isOtherPlan(shown, drain({ approval: { ...shown.approval!, digest: 'two' } }))).toBe(true);
  expect(isOtherPlan(shown, drain({ id: 'd2' }))).toBe(true);
  expect(isOtherPlan(shown, undefined)).toBe(true);
  expect(isOtherPlan(drain({ state: 'running' }), undefined)).toBe(false);
  expect(isOtherPlan(undefined, drain())).toBe(false);
});

test('only a node that the agent may have cordoned is stranded', () => {
  expect(isStranded(draining({ connected: false, current: drain() }))).toBe(false);
  expect(isStranded(draining({ connected: false, current: drain({ state: 'running' }) }))).toBe(true);
  expect(isStranded(draining({ canDrain: false, current: drain({ state: 'starting' }) }))).toBe(true);
  expect(isStranded(draining({ current: drain({ state: 'running' }) }))).toBe(false);
  expect(uncordonCommand('ip-10-0-0-1.example')).toBe('kubectl uncordon ip-10-0-0-1.example');
});

test('it looks often only while something happens by itself', () => {
  expect(isMoving(draining({ current: drain() }))).toBe(false);
  expect(isMoving(draining({ current: drain({ state: 'running' }) }))).toBe(true);
  expect(isMoving(draining({ search: { nodes: 0, blocked: [], wanted: 'example-node' } }))).toBe(true);
});

test('the form sends what it got, and only what the server takes', () => {
  const { settings } = draining();
  expect(settingsOf(formOf(settings))).toEqual(settings);
  expect(formErrors(formOf(settings))).toEqual({ nodes: undefined, ready: undefined, removal: undefined });
  for (const nodes of ['', '0', '21', '1.5', '-1', '1e1']) expect(formErrors({ ...formOf(settings), nodes }).nodes).toBeDefined();
  expect(formErrors({ ...formOf(settings), ready: '61' }).ready).toBeDefined();
  expect(formErrors({ ...formOf(settings), removal: '4' }).removal).toBeDefined();
});

test('texts', () => {
  expect([minutes(600), minutes(60), minutes(3600), minutes(5400), minutes(7200)]).toEqual(['10 minutes', '1 minute', '1 hour', '90 minutes', '2 hours']);
  expect(gitFixText({ oneAtATime: true })).toContain('maxUnavailable: 1');
  expect(gitFixText({ annotation: 'example.com/a' })).toContain('removed');
  expect(gitFixText({ annotation: 'example.com/a', value: 'true' })).toContain('"true"');
  const problem = (status: number, code: string) => new ProblemError('because', status, code);
  expect(drainProblem(problem(409, 'change_differs'), 'Nothing was approved')).toContain('another one by now');
  expect(drainProblem(problem(409, 'drain_ended'), 'Nothing was approved')).toBe('Nothing was approved: because.');
});
