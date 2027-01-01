import { describe, expect, test } from 'bun:test';
import { mayAddClusters, mayChangePolicy, mayOverride, mayRenewTokens, mayWritePolicies } from './access';
import { curl } from './apiCall';
import { differences, guardrailConflicts, inputOf, overruling, parsePolicy, policyDraft, policyValues, scopeText, type Policy } from './policies';
import { override, policy, serverInfo } from './v2/testFixtures';
import { overrideDraft, parseOverride } from './overrides';
import type { Schemas } from './v2/client';

const caller = (role: Schemas['Caller']['role'], over: Partial<Omit<Schemas['Caller'], 'grants'>> = {}) => serverInfo({ caller: { role, authenticated: true, ...over } });

const at = (cluster: string) => ({ cluster, namespace: 'apps' });

describe('what the caller may do', () => {
  test('policies and clusters need an admin, overrides an operator', () => {
    const may = (info: Schemas['ServerInfo'] | undefined) => [mayWritePolicies(info), mayAddClusters(info), mayRenewTokens(info, 'a'), mayOverride(info, at('a'))];
    expect(may(undefined)).toEqual([false, false, false, false]);
    expect(may(caller('viewer'))).toEqual([false, false, false, false]);
    expect(may(caller('operator'))).toEqual([false, false, false, true]);
    expect(may(caller('admin'))).toEqual([true, true, true, true]);
  });

  test('without API keys everyone can write, but not administer', () => {
    const open = caller('admin', { authenticated: false });
    expect([mayWritePolicies(open), mayAddClusters(open), mayOverride(open, at('a'))]).toEqual([false, false, true]);
  });

  test('a limited key only changes what is in its clusters', () => {
    const info = caller('admin', { clusters: ['a'] });
    expect([mayAddClusters(info), mayRenewTokens(info, 'a'), mayRenewTokens(info, 'b'), mayOverride(info, at('b'))]).toEqual([false, true, false, false]);
    const may = (scope: Schemas['PolicyScope']) => mayChangePolicy(info, policy('p', { scope }));
    expect(may({ include: [{ clusters: ['a'] }], exclude: [{ namespaces: ['x'] }] })).toBe(true);
    expect([may({}), may({ include: [{ clusters: ['a'] }, { namespaces: ['x'] }] }), may({ include: [{ clusters: ['a*'] }] }), may({ include: [{ clusters: ['a'] }], exclude: [{ clusters: ['b'] }] })]).toEqual([false, false, false, false]);
    expect(mayChangePolicy(info, policy('p', { scope: { include: [{ clusters: ['a'] }], otherClusters: true } }))).toBe(false);
  });
});

describe('the policy form', () => {
  const full = policy('full', {
    description: 'About it',
    mode: 'recommend',
    preset: 'careful',
    scope: { include: [{ namespaces: ['shop', 'team-*'] }], exclude: [{ kinds: ['CronJob'] }] },
    settings: { analysisWindow: '14d', excludeContainers: ['proxy'], recommendationPolicy: { limits: { cpu: 'no-limit' }, runtimeMemoryCap: { enabled: false } }, strategy: 'percentile', strategyParameters: { cpuPercentile: 95 } },
    guardrails: { minCPU: '50m', maxChangePercent: 40 },
  });
  const parse = (over: Partial<ReturnType<typeof policyDraft>>, base?: Policy, others: Policy[] = [], clusters?: string[]) => parsePolicy({ ...policyDraft(base, clusters), name: 'new', priority: '10', ...over }, base, others, clusters);

  test('a policy that nobody edits is written as it is', () => {
    const { input, valid } = parsePolicy(policyDraft(full), full, [full]);
    expect(valid).toBe(true);
    expect(input).toEqual(inputOf(full));
    expect(Object.keys(input)).not.toContain('revision');
  });

  test('settings of a newer server stay', () => {
    const newer = policy('newer', { settings: { someday: 1, recommendationPolicy: { limits: { gpu: 'x' } } } as never });
    expect(parsePolicy(policyDraft(newer), newer, []).input.settings).toEqual(newer.settings);
  });

  test('limits without a field in the form stay, also next to those of an approval', () => {
    const guardrails: Policy['guardrails'] = { maxForecastErrorPercent: 12, maxForecastExtraPodHoursPercent: 7, approval: { required: true, allowSelf: false, expiresAfter: '24h' } };
    const base = policy('a', { guardrails });
    const draft = policyDraft(base);
    const { input, valid } = parsePolicy({ ...draft, description: 'Edited', guardrails: { ...draft.guardrails, maxCPU: '2' } }, base, [base]);
    expect(valid).toBe(true);
    expect(input.guardrails).toEqual({ ...guardrails, maxCPU: '2' });
  });

  test('what is emptied is removed, with the objects around it', () => {
    const draft = policyDraft(full);
    const { input } = parsePolicy({ ...draft, mode: '', preset: '', description: ' ', include: [], exclude: [], settings: { analysisWindow: '7d' }, guardrails: {} }, full, []);
    expect(input).toEqual({ priority: 100, enabled: true, scope: {}, settings: { analysisWindow: '7d' }, guardrails: {} });
  });

  test('says what is wrong', () => {
    expect(parse({ name: 'Not Valid' }).errors.name).toBeDefined();
    for (const priority of ['', '0', '1.5', '1000001', '-3']) expect(parse({ priority }).errors.priority).toContain('whole number');
    expect(parse({ priority: '100' }, undefined, [full]).errors.priority).toBe('The policy full has this priority');
    expect(parse({ guardrails: { minCPU: '2', maxCPU: '500m' } }).errors.guardrails).toEqual({ maxCPU: 'Less than the lowest' });
    const approval = (over: Record<string, string>) => parse({ guardrails: Object.fromEntries(Object.entries(over).map(([k, v]) => [`approval.${k}`, v])) });
    expect(approval({ required: 'true', allowSelf: 'false', expiresAfter: '3d' }).input.guardrails).toEqual({ approval: { required: true, allowSelf: false, expiresAfter: '3d' } });
    expect(approval({ allowSelf: 'true' }).errors.guardrails).toHaveProperty(['approval.allowSelf']);
    for (const time of ['30m', '8d', '6d25h', 'soon']) expect(approval({ required: 'true', expiresAfter: time }).errors.guardrails).toHaveProperty(['approval.expiresAfter']);
    for (const time of ['1h', '60m', '7d', '1w']) expect(approval({ required: 'true', expiresAfter: time }).valid).toBe(true);
    expect(parse({ guardrails: { minMemory: 'lots', maxChangePercent: '0' } }).errors.guardrails).toMatchObject({ minMemory: expect.any(String), maxChangePercent: expect.any(String) });
    expect(parse({ settings: { analysisWindow: '7 days', strategyParameters: '[1]' } }).errors.settings).toMatchObject({ analysisWindow: expect.any(String), strategyParameters: expect.any(String) });
    expect(parse({ settings: { strategyParameters: '{"a": 1}' } }).errors.settings.strategyParameters).toBe('Needs a strategy');
  });

  test('a deleted policy can be created again while the list still has it', () => {
    expect(parsePolicy(policyDraft(full), undefined, [full]).valid).toBe(true);
  });

  test('an empty row would match everything, so it is refused where that is a surprise', () => {
    const [empty] = policyDraft(policy('p', { scope: { include: [{}] } })).include;
    const row = { ...empty, id: -1, namespaces: 'shop' };
    expect(parse({ include: [empty] }).valid).toBe(true);
    expect(parse({ include: [row, empty] }).errors.include).toBeDefined();
    expect(parse({ exclude: [empty] }).errors.exclude).toBeDefined();
  });

  test('a limited key has to name its clusters', () => {
    expect(parse({}, undefined, [], ['a']).input.scope).toEqual({ include: [{ clusters: ['a'] }] });
    expect(parse({}, undefined, [], ['a']).valid).toBe(true);
    expect(parse({ include: [] }, undefined, [], ['a']).errors.include).toContain('only a');
    const [row] = policyDraft(undefined, ['a']).include;
    expect(parse({ include: [{ ...row, clusters: '*' }] }, undefined, [], ['a']).errors.include).toBeDefined();
  });
});

describe('policies in words', () => {
  test('the scope', () => {
    expect(scopeText({})).toBe('Every workload');
    expect(scopeText({ include: [{ namespaces: ['a', 'b'], kinds: ['Job'] }, { names: ['x'] }], exclude: [{ clusters: ['dev'] }], otherClusters: true })).toBe(
      'Namespaces a, b · kind Job; or name x, except cluster dev, and other clusters',
    );
  });

  test('its own values win over the preset', () => {
    const preset = { name: 'careful', description: '', settings: { minChangePercent: 20, cooldownPeriod: '14d' }, guardrails: { minCPU: '10m' } };
    expect(policyValues(policy('p', { preset: 'careful', settings: { minChangePercent: 5 } }), [preset])).toEqual({
      settings: [
        { name: 'cooldownPeriod', value: '14d', fromPreset: true },
        { name: 'minChangePercent', value: 5, fromPreset: false },
      ],
      guardrails: [{ name: 'minCPU', value: '10m', fromPreset: true }],
    });
  });

  test('what somebody else changed', () => {
    const before = inputOf(policy('p', { guardrails: { minCPU: '50m' } }));
    const after = inputOf(policy('p', { mode: 'write', guardrails: { minCPU: '100m' } }));
    expect(differences(before, after).map((d) => [d.label, d.before, d.after])).toEqual([
      expect.arrayContaining(['50m', '100m']),
      ['Mode', '—', 'Makes changes'],
    ]);
    expect(differences(before, before)).toEqual([]);
  });
});

describe('a policy that only recommends', () => {
  const weak = policy('weak', { priority: 10, mode: 'recommend', scope: { include: [{ namespaces: ['shop'] }] } });
  const over = (over: Partial<Policy>) => overruling(weak, [policy('strong', { priority: 20, mode: 'write', ...over })]).map((p) => p.name);

  test('loses against one with a higher priority that writes, where both match', () => {
    expect(over({})).toEqual(['strong']);
    expect([over({ priority: 5 }), over({ mode: 'recommend' }), over({ enabled: false }), over({ scope: { include: [{ namespaces: ['data'] }] } })]).toEqual([[], [], [], []]);
    expect(overruling({ ...weak, mode: 'write' }, [policy('strong', { priority: 20, mode: 'write' })])).toEqual([]);
  });
});

describe('guardrails that contradict each other', () => {
  const low = policy('low', { guardrails: { minMemory: '2Gi' }, scope: { include: [{ namespaces: ['team-*'] }] } });
  const high = (over: Partial<Policy>) => policy('high', { guardrails: { maxMemory: '1Gi' }, ...over });
  const found = (...policies: Policy[]) => guardrailConflicts(policies, []).map((c) => `${c.low.name} ${c.high.name} ${c.resource}`);

  test('only when a workload can match both', () => {
    expect(found(low, high({}))).toEqual(['low high memory']);
    expect(found(low, high({ scope: { include: [{ namespaces: ['team-a'] }] } }))).toEqual(['low high memory']);
    expect(found(low, high({ scope: { include: [{ namespaces: ['shop'] }] } }))).toEqual([]);
  });

  test('not when they fit, or one is off', () => {
    expect(found(low, high({ guardrails: { maxMemory: '2048Mi' } }))).toEqual([]);
    expect(found(low, high({ enabled: false }))).toEqual([]);
    expect(found()).toEqual([]);
  });
});

describe('the override form', () => {
  const writeBack = { repository: 'github.com/example/deployments', path: 'apps/api.yaml', type: 'flux-helmrelease', helmValuePath: 'resources', flux: { name: 'api', valuesConfigMap: { name: 'api-values', key: 'values.yaml' } }, branch: 'main', includeInitContainers: true, autoscaler: { path: 'apps/api-hpa.yaml', helmValuePath: 'autoscaling.metrics' } } as const;

  test('an override that nobody edits is written as it is', () => {
    const o = override({ reason: 'Load test', paused: true, settings: { minChangePercent: 25 }, writeBack });
    expect(parseOverride(overrideDraft(o), o)).toMatchObject({ valid: true, input: { reason: 'Load test', paused: true, settings: { minChangePercent: 25 }, writeBack } });
  });

  test('the file goes when it is switched off, and has to be complete when it is on', () => {
    const o = override({ writeBack });
    expect(parseOverride({ ...overrideDraft(o), hasFile: false }, o).input.writeBack).toBeUndefined();
    expect(parseOverride({ ...overrideDraft(), hasFile: true })).toMatchObject({ valid: false, fileMissing: true });
  });
});

describe('the API call', () => {
  test('keeps the key out of the command and quotes the values', () => {
    const text = curl({ method: 'PUT', path: '/policies/p', etag: '"3"', body: { description: "it's $HOME" } });
    expect(text).toContain('$SARTOR_API_KEY');
    expect(text).toContain(`If-Match: "3"`);
    const run = Bun.spawnSync(['sh', '-c', text.replace('curl', "printf '%s\\n'")], { env: { SARTOR_URL: 'http://x', SARTOR_API_KEY: 'k' } });
    expect(run.stdout.toString()).toContain(`"description": "it's $HOME"`);
  });
});
