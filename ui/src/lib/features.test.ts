import { describe, expect, test } from 'bun:test';
import { hasFeature, knowsFeature, offReason } from './features';
import { managesAlerts, mayFix, mayReadLogs, seesEverything } from './rights';
import { serverInfo } from './v2/testFixtures';
import type { Schemas } from './v2/client';

type Info = Schemas['ServerInfo'];

describe('features', () => {
  test('a feature that is known but not set up is off, and says why', () => {
    const info = serverInfo({ features: ['alerts', 'messages'], missing: [{ feature: 'messages', reason: 'No service is set up' }] as Info['missing'] });
    expect([hasFeature(info, 'alerts'), knowsFeature(info, 'alerts'), offReason(info, 'alerts')]).toEqual([true, true, undefined]);
    expect([hasFeature(info, 'messages'), knowsFeature(info, 'messages'), offReason(info, 'messages')]).toEqual([false, true, 'No service is set up']);
    expect([hasFeature(info, 'promotions'), knowsFeature(info, 'promotions')]).toEqual([false, false]);
  });

  test('servers that say nothing about features have none', () => {
    for (const info of [undefined, serverInfo({ features: undefined })]) expect([hasFeature(info, 'alerts'), knowsFeature(info, 'alerts')]).toEqual([false, false]);
  });
});

describe('rights', () => {
  const PLACE = { cluster: 'east', namespace: 'shop' };
  const who = (caller: object) => serverInfo({ caller: { authenticated: true, role: 'viewer', ...caller } as Info['caller'] });

  test('one role with clusters, as older servers send it', () => {
    expect(seesEverything(who({}))).toBe(true);
    const limited = who({ role: 'admin', clusters: ['east'] });
    expect([seesEverything(limited), managesAlerts(limited), mayFix(limited, PLACE), mayFix(limited, { cluster: 'west' }), mayFix(limited, undefined)]).toEqual([false, false, true, false, false]);
  });

  test('several rights, with patterns', () => {
    const info = who({ role: 'operator', grants: [{ role: 'viewer' }, { role: 'operator', clusters: ['ea*'], namespaces: ['shop'] }] });
    expect(seesEverything(info)).toBe(true);
    expect([PLACE, { cluster: 'east', namespace: 'pay' }, { cluster: 'west', namespace: 'shop' }, { cluster: 'east' }].map((p) => mayFix(info, p))).toEqual([true, false, false, false]);
    // The point is no wildcard.
    expect(mayFix(who({ grants: [{ role: 'admin', clusters: ['a.b'] }] }), { cluster: 'axb' })).toBe(false);
  });

  test('viewers read no logs, approvers do but open no pull request', () => {
    expect(mayReadLogs(who({}), PLACE)).toBe(false);
    const approver = who({ role: 'approver' });
    expect([mayReadLogs(approver, PLACE), mayFix(approver, PLACE)]).toEqual([true, false]);
  });

  test('without a sign-in nobody changes routes, and nobody has rights before the server answered', () => {
    const nobody = who({ role: 'admin', authenticated: false });
    expect([managesAlerts(nobody), mayReadLogs(nobody, PLACE), mayFix(nobody, PLACE)]).toEqual([false, false, false]);
    expect([seesEverything(undefined), managesAlerts(undefined), mayReadLogs(undefined, PLACE)]).toEqual([false, false, false]);
  });
});
