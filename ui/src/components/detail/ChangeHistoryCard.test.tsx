import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import type { Tailoring } from '@/lib/api';
import { changeHistory, triggerPhaseHint, triggerSummary } from '@/lib/changeHistory';
import { CHANGE_RECORDS } from '@/lib/serverContract.fixtures';
import { scalingTarget } from '@/lib/v2/testFixtures';
import { ChangeHistoryCard } from './ChangeHistoryCard';

const history = (changes: unknown) => changeHistory({ status: { changes } } as unknown as Pick<Tailoring, 'status'>);
const [RECORD] = CHANGE_RECORDS;
const KEPT = 'All changes since Sartor uses a database.';
const html = (changes: unknown) => renderToStaticMarkup(<ChangeHistoryCard changes={history(changes)} kept={KEPT} />);
const text = (changes: unknown) => html(changes).replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ');

describe('changeHistory', () => {
  test('a server without records has no history', () => {
    for (const raw of [undefined, null, {}, 'x', [null, 'x']]) expect(history(raw)).toEqual([]);
  });

  test('compares the values before and after', () => {
    const [c] = history(CHANGE_RECORDS);
    expect(c).toMatchObject({ title: 'PR #12', state: 'merged', commit: '6f1c2d9', url: RECORD.prUrl });
    expect(c.containers[0].values.map((v) => [v.label, v.before, v.written, v.change, v.tone])).toEqual([
      ['CPU request', '1000m', '500m', '−500m', 'good'],
      ['Memory request', '1Gi', '0.75Gi', '−0.25Gi', 'good'],
      ['Memory limit', '2Gi', '1Gi', '−1Gi', 'good'],
    ]);
    expect(c.total).toBe('CPU −1.5 cores · Memory −768Mi requested at 3 pods');
  });

  test('shows the scaling targets that a change converts', () => {
    const change = { ...RECORD, autoscaling: { path: 'apps/hpa.yaml', liveAt: '2026-12-02T10:00:00Z', targets: [scalingTarget({ state: 'converted' }), null, { resource: 'cpu' }] } };
    expect(history([change])[0].scaling?.targets).toHaveLength(1);
    expect(text([change])).toMatch(/Scaling targets in apps\/hpa\.yaml .*in the cluster since .*CPU, HPA example-api 70% of 1000m → to 700m per pod/);
    for (const bad of [undefined, null, 'x', {}, { targets: [] }]) expect(history([{ ...RECORD, autoscaling: bad }])[0].scaling).toBeUndefined();
  });

  test('a value that was not set before is new and not part of the total', () => {
    const [c] = history([{ ...RECORD, before: [{ name: 'app' }] }]);
    expect(c.containers[0].values[0]).toMatchObject({ before: 'none set', change: 'new' });
    expect(c.total).toBeUndefined();
  });

  test('without a replica count the total is per pod', () => {
    expect(history([{ ...RECORD, replicas: undefined }])[0].total).toContain('requested per pod');
    expect(history([{ ...RECORD, replicas: 0 }])[0].total).toContain('requested per pod');
  });

  test('the total of a job is an average over the day', () => {
    const total = (podSecondsPerDay: unknown) => history([{ ...RECORD, replicas: undefined, podSecondsPerDay }])[0].total;
    expect(total(43200)).toBe('CPU −250m · Memory −128Mi requested on average, running 12h a day');
    expect(total(1)).toBe('CPU <0.1m · Memory <0.01Mi requested on average, running 1s a day');
    expect(total(0)).toBeUndefined();
    for (const bad of [-1, 'x', null]) expect(total(bad)).toContain('requested per pod');
  });

  describe('a change of another workload', () => {
    const target = { group: 'apps', kind: 'Deployment', namespace: 'apps', name: 'example-api' };
    const other = (then: unknown, now: object) =>
      changeHistory({ metadata: { name: 'example', namespace: 'apps' }, spec: { target: now }, status: { changes: [{ ...RECORD, target: then }] } } as unknown as Tailoring);

    test('is named', () => {
      const changes = other(target, { kind: 'Deployment', name: 'example-web' });
      expect(changes[0].otherTarget).toBe('Deployment apps/example-api');
      expect(renderToStaticMarkup(<ChangeHistoryCard changes={changes} kept={KEPT} />)).toContain('for Deployment apps/example-api, the target at that time');
      expect(other({ ...target, cluster: 'example-east' }, { kind: 'Deployment', name: 'example-api' })[0].otherTarget).toBe('Deployment apps/example-api in example-east');
      expect(other(target, { kind: 'StatefulSet', name: 'example-api' })[0].otherTarget).toBe('Deployment apps/example-api');
      expect(other(target, { kind: 'Deployment', name: 'example-api', namespace: 'data' })[0].otherTarget).toBe('Deployment apps/example-api');
    });

    test('is not claimed for the current target or a record without one', () => {
      expect(other(target, { kind: 'Deployment', name: 'example-api' })[0].otherTarget).toBeUndefined();
      expect(other(target, { kind: 'Deployment', name: 'example-api', namespace: 'apps' })[0].otherTarget).toBeUndefined();
      for (const unknown of [undefined, null, 'x', {}, { name: 'example-web' }]) {
        expect(other(unknown, { kind: 'Deployment', name: 'example-api' })[0].otherTarget).toBeUndefined();
      }
      expect(text(CHANGE_RECORDS)).not.toContain('the target at that time');
    });
  });

  test('GitLab merge requests are called MRs', () => {
    expect(history([{ ...RECORD, provider: 'gitlab' }])[0].title).toBe('MR !12');
  });

  test('only web links become links', () => {
    expect(html([{ ...RECORD, prUrl: 'javascript:alert(1)' }])).not.toContain('href');
    expect(html(CHANGE_RECORDS)).toContain(`href="${RECORD.prUrl}"`);
  });
});

describe('ChangeHistoryCard', () => {
  test('says how far back it goes, and offers older changes only when there are some', () => {
    expect(text(CHANGE_RECORDS)).toContain(KEPT);
    expect(text(CHANGE_RECORDS)).not.toContain('Show older changes');
    const more = (loadingMore: boolean) => renderToStaticMarkup(<ChangeHistoryCard changes={history(CHANGE_RECORDS)} kept={KEPT} onMore={() => {}} loadingMore={loadingMore} />);
    expect(more(false)).toContain('Show older changes');
    expect(more(true)).toMatch(/<button[^>]*disabled=""[^>]*>Loading…/);
  });

  test('a failure keeps the changes that were loaded', () => {
    const shown = renderToStaticMarkup(<ChangeHistoryCard changes={history(CHANGE_RECORDS)} kept={KEPT} error="HTTP 500" />);
    expect(shown).toContain('Could not load the changes: HTTP 500');
    expect(shown).toContain('PR #12');
  });

  test('shows the result after the merge with its evidence', () => {
    const shown = text(CHANGE_RECORDS);
    expect(shown).toContain('Verified No OOM kills and no added cpu throttling in the 3 days after the rollout.');
    expect(shown).toContain('OOM kills None → to None');
    expect(shown).toContain('CPU throttling No CPU limit → to No CPU limit');
    expect(shown).toContain('In the 7 days before the merge → since the rollout.');
  });

  test('a container without signals is unknown, not fine', () => {
    const [v] = history([{ ...RECORD, baseline: [], verification: { phase: 'Inconclusive', after: [{ name: 'app', oomKills: 2 }] } }]).map((c) => c.verification);
    expect(v?.evidence).toEqual([
      {
        container: 'app',
        signals: [
          { label: 'OOM kills', before: 'Unknown', after: '2' },
          { label: 'CPU throttling', before: 'Unknown', after: 'Unknown' },
        ],
      },
    ]);
  });

  test('shows no evidence before both periods were read, and nothing on older servers', () => {
    expect(history([{ ...RECORD, verification: { phase: 'AwaitingRollout' } }])[0].verification).toMatchObject({ label: 'Awaiting rollout', evidence: [] });
    expect(history([{ ...RECORD, verification: { phase: 'Paused' } }])[0].verification).toMatchObject({ label: 'Paused', tone: 'neutral' });
    expect(history([{ ...RECORD, verification: undefined }])[0].verification).toBeUndefined();
    expect(text([{ ...RECORD, verification: undefined }])).not.toContain('since the rollout');
  });

  test('says when the values were not recorded', () => {
    expect(text([{ ...RECORD, before: [], written: [] }])).toContain('The values were not recorded for this change.');
  });

  test('shows a forecast trigger change without complaining about missing values', () => {
    const shown = text([
      {
        ...RECORD,
        before: [],
        written: [],
        verification: undefined,
        trigger: { scaledObject: 'web', action: 'added', url: 'http://sartor-forecast/v1/shop/web', fallbackReplicas: 3, result: 'read', appliedAt: '2026-12-30T12:00:00Z' },
      },
    ]);
    expect(shown).toContain('Add the forecast trigger to web');
    expect(shown).toContain('Read by KEDA');
    expect(shown).toContain('3 pods');
    expect(shown).toContain('http://sartor-forecast/v1/shop/web');
    expect(shown).not.toContain('not recorded');
  });

  test('explains why a change can stay open', () => {
    expect(text([{ ...RECORD, state: 'open' }])).toContain('--track-pull-requests');
    expect(text(CHANGE_RECORDS)).not.toContain('--track-pull-requests');
  });
});

describe('a change of only the forecast trigger', () => {
  const removed = { action: 'removed', scaledObject: 'web' } as const;

  test('says what it does, also when it was never merged', () => {
    expect(triggerSummary(removed)).toBe('Take the forecast trigger out of web');
  });

  test('never speaks of new values', () => {
    expect(triggerPhaseHint({ ...removed, result: 'notApplied' }, 'merged')).toBe('Merged, not applied in the cluster yet');
    expect(triggerPhaseHint({ ...removed, result: 'applied' }, 'rolledOut')).toBe('Removed from the cluster');
    expect(triggerPhaseHint(removed, 'merged')).toBe("The ScaledObject in the cluster doesn't have the change yet");
    expect(triggerPhaseHint(removed, 'closed')).toBeUndefined();
  });
});
