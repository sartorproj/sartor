import { covers, meet } from './names';
import { parseResource } from './resourceUnits';
import { draftsOf, flatten, GUARDRAIL_FIELDS, parseDrafts, SETTING_FIELDS, settingLabel, settingValue, splitNames, type Drafts } from './sizing';
import { omit } from './utils';
import type { Schemas } from './v2/client';

export type Policy = Schemas['Policy'];
export type PolicyInput = Schemas['PolicyInput'];
type Selector = Schemas['WorkloadSelector'];

export const SELECTOR_KEYS = ['clusters', 'namespaces', 'kinds', 'names'] as const;
export type SelectorKey = (typeof SELECTOR_KEYS)[number];

export interface SelectorDraft extends Record<SelectorKey, string> {
  id: number;
}

let nextId = 0;
export const selectorDraft = (s: Selector = {}): SelectorDraft => ({
  id: nextId++,
  clusters: s.clusters?.join(', ') ?? '',
  namespaces: s.namespaces?.join(', ') ?? '',
  kinds: s.kinds?.join(', ') ?? '',
  names: s.names?.join(', ') ?? '',
});

const selectorOf = (draft: SelectorDraft): Selector =>
  Object.fromEntries(SELECTOR_KEYS.map((key) => [key, splitNames(draft[key])] as const).filter(([, names]) => names.length > 0));

export interface PolicyDraft {
  name: string;
  description: string;
  priority: string;
  enabled: boolean;
  /** Empty when the policy leaves it to others. */
  mode: string;
  preset: string;
  include: SelectorDraft[];
  exclude: SelectorDraft[];
  settings: Drafts;
  guardrails: Drafts;
}

/** A policy as it is written: without what only the server sets. */
export function inputOf(policy: Policy): PolicyInput {
  return { ...omit(policy, 'name', 'revision', 'createdAt', 'updatedAt', 'createdBy', 'updatedBy'), scope: omit(policy.scope, 'otherClusters', 'otherNamespaces') };
}

export function policyDraft(policy?: Policy, clusters?: string[]): PolicyDraft {
  return {
    name: policy?.name ?? '',
    description: policy?.description ?? '',
    priority: policy ? String(policy.priority) : '',
    enabled: policy?.enabled ?? true,
    mode: policy?.mode ?? '',
    preset: policy?.preset ?? '',
    // A key for some clusters can only write policies that name them.
    include: policy ? (policy.scope.include ?? []).map(selectorDraft) : clusters ? [selectorDraft({ clusters })] : [],
    exclude: (policy?.scope.exclude ?? []).map(selectorDraft),
    settings: draftsOf(SETTING_FIELDS, policy?.settings),
    guardrails: draftsOf(GUARDRAIL_FIELDS, policy?.guardrails),
  };
}

export const POLICY_NAME = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

export interface PolicyErrors {
  name?: string;
  priority?: string;
  description?: string;
  include?: string;
  exclude?: string;
  settings: Record<string, string>;
  guardrails: Record<string, string>;
}

export interface ParsedPolicy {
  input: PolicyInput;
  errors: PolicyErrors;
  valid: boolean;
}

/** What the form says, on top of the policy it started from. */
export function parsePolicy(draft: PolicyDraft, base: Policy | undefined, others: Policy[], clusters?: string[]): ParsedPolicy {
  const settings = parseDrafts(SETTING_FIELDS, draft.settings, base?.settings ?? {});
  const guardrails = parseDrafts(GUARDRAIL_FIELDS, draft.guardrails, base?.guardrails ?? {});
  const errors: PolicyErrors = { settings: settings.errors, guardrails: guardrails.errors };
  const include = draft.include.map(selectorOf);
  const exclude = draft.exclude.map(selectorOf);
  const named = (cluster: string) => !clusters || clusters.some((c) => covers(c, cluster));
  const isEmpty = (s: Selector) => Object.keys(s).length === 0;

  if (!POLICY_NAME.test(draft.name.trim())) errors.name = 'At most 63 lower case letters, digits and dashes';
  const priority = Number(draft.priority);
  const taken = others.find((p) => p.priority === priority && p.name !== draft.name.trim());
  if (!/^\d+$/.test(draft.priority.trim()) || priority < 1 || priority > 1_000_000) errors.priority = 'A whole number from 1 to 1000000';
  else if (taken) errors.priority = `The policy ${taken.name} has this priority`;
  if (draft.description.length > 1000) errors.description = 'At most 1000 characters';
  if (include.length > 1 && include.some(isEmpty)) errors.include = 'An empty row matches every workload. Fill it in or remove it.';
  if (exclude.some(isEmpty)) errors.exclude = 'An empty row leaves out every workload. Fill it in or remove it.';
  if (clusters && (include.length === 0 || include.some((s) => !s.clusters?.every((c) => named(c)))))
    errors.include = `You administer only ${clusters.join(', ')}, so every row has to name only these clusters.`;
  if (clusters && exclude.some((s) => s.clusters?.some((c) => !named(c)))) errors.exclude ??= `You administer only ${clusters.join(', ')}, so no other cluster can be named.`;

  const kept: Partial<PolicyInput> = base ? omit(inputOf(base), 'mode', 'preset', 'description') : {};
  const input: PolicyInput = {
    ...kept,
    ...(draft.description.trim() && { description: draft.description.trim() }),
    priority,
    enabled: draft.enabled,
    scope: { ...(include.some((s) => !isEmpty(s)) && { include }), ...(exclude.length > 0 && { exclude }) },
    ...(draft.mode && { mode: draft.mode as Schemas['PolicyMode'] }),
    ...(draft.preset && { preset: draft.preset }),
    settings: settings.value,
    guardrails: guardrails.value,
  };
  const { settings: s, guardrails: g, ...own } = errors;
  return { input, errors, valid: [s, g, own].every((e) => Object.keys(e).length === 0) };
}

const SELECTOR_NOUNS: Record<SelectorKey, [one: string, many: string]> = {
  clusters: ['cluster', 'clusters'],
  namespaces: ['namespace', 'namespaces'],
  kinds: ['kind', 'kinds'],
  names: ['name', 'names'],
};

export function selectorText(s: Selector): string {
  const parts = SELECTOR_KEYS.flatMap((key) => (s[key]?.length ? [`${SELECTOR_NOUNS[key][s[key].length === 1 ? 0 : 1]} ${s[key].join(', ')}`] : []));
  return parts.length === 0 ? 'every workload' : parts.join(' · ');
}

export function scopeText({ include, exclude, otherClusters, otherNamespaces }: Schemas['PolicyScope']): string {
  const text = include?.length ? include.map(selectorText).join('; or ') : 'Every workload';
  const but = exclude?.length ? `, except ${exclude.map(selectorText).join('; ')}` : '';
  const others = [otherClusters && 'clusters', otherNamespaces && 'namespaces'].filter(Boolean).join(' and ');
  return `${text[0].toUpperCase()}${text.slice(1)}${but}${others ? `, and other ${others}` : ''}`;
}

/** What the policy sets, with the values of its preset. */
export function policyValues(policy: Pick<Policy, 'settings' | 'guardrails' | 'preset'>, presets: Schemas['PolicyPreset'][]) {
  const preset = presets.find((p) => p.name === policy.preset);
  const rows = (own: object, from: object | undefined) => {
    const [mine, theirs] = [flatten(own), flatten(from ?? {})];
    return [...new Set([...Object.keys(mine), ...Object.keys(theirs)])].sort().map((name) => ({ name, value: name in mine ? mine[name] : theirs[name], fromPreset: !(name in mine) }));
  };
  return { settings: rows(policy.settings, preset?.settings), guardrails: rows(policy.guardrails, preset?.guardrails) };
}

export const modeText = (mode: string | undefined): string => (mode === 'write' ? 'Makes changes' : mode === 'recommend' ? 'Only recommends' : (mode ?? 'Left to others'));

type Scoped = Pick<Policy, 'scope'>;

function mayMeet(a: Scoped, b: Scoped): boolean {
  const all: Selector[] = [{}];
  return (a.scope.include ?? all).some((x) => (b.scope.include ?? all).some((y) => SELECTOR_KEYS.every((key) => !x[key] || !y[key] || x[key].some((m) => y[key]!.some((n) => meet(m, n))))));
}

/** The policies whose mode decides instead of the one of this policy, for workloads that match both. */
export const overruling = (policy: Pick<PolicyInput, 'priority' | 'mode' | 'enabled'> & Scoped, others: Policy[]): Policy[] =>
  policy.mode === 'recommend' && policy.enabled !== false
    ? others.filter((p) => p.enabled && p.mode === 'write' && p.priority > policy.priority && mayMeet(policy, p)).sort((a, b) => b.priority - a.priority)
    : [];

/** The enabled policies that can match the same workloads, the highest priority first. */
export function placeOf(policy: PolicyInput, others: Policy[]): { above: Policy[]; below: Policy[] } {
  const rivals = others.filter((p) => p.enabled && mayMeet({ scope: policy.scope ?? {} }, p)).sort((a, b) => b.priority - a.priority);
  return { above: rivals.filter((p) => p.priority > policy.priority), below: rivals.filter((p) => p.priority < policy.priority) };
}

export interface GuardrailConflict {
  low: Policy;
  high: Policy;
  resource: 'CPU' | 'memory';
  min: string;
  max: string;
}

/** Enabled policies whose limits no value can keep, if a workload matches both. */
export function guardrailConflicts(policies: Policy[], presets: Schemas['PolicyPreset'][]): GuardrailConflict[] {
  const limits = policies
    .filter((p) => p.enabled)
    .map((policy) => ({ policy, values: Object.fromEntries(policyValues(policy, presets).guardrails.map((g) => [g.name, String(g.value)])) }));
  return (['CPU', 'Memory'] as const).flatMap((name) => {
    const ends = (key: string) =>
      limits.flatMap(({ policy, values }) => {
        const amount = parseResource(values[key]);
        return amount === undefined ? [] : [{ policy, amount, text: values[key] }];
      });
    const highest = ends(`max${name}`);
    return ends(`min${name}`).flatMap((min) =>
      highest
        .filter((max) => min.policy !== max.policy && min.amount > max.amount && mayMeet(min.policy, max.policy))
        .map((max): GuardrailConflict => ({ low: min.policy, high: max.policy, resource: name === 'CPU' ? 'CPU' : 'memory', min: min.text, max: max.text })),
    );
  });
}

const OWN_LABELS: Record<string, string> = {
  description: 'Description',
  priority: 'Priority',
  enabled: 'Enabled',
  mode: 'Mode',
  preset: 'Preset',
  'scope.include': 'Applies to',
  'scope.exclude': 'Except',
  reason: 'Reason',
  paused: 'Paused',
};

export interface Difference {
  name: string;
  label: string;
  before: string;
  after: string;
}

function valueText(name: string, value: unknown): string {
  if (name.startsWith('scope.') && Array.isArray(value)) return value.map((s) => selectorText(s as Selector)).join('; ');
  if (name === 'mode' && typeof value === 'string') return modeText(value);
  return settingValue(name.replace(/^settings\./, ''), value);
}

/** What differs between two policies or overrides, as they are written. */
export function differences(before: object, after: object): Difference[] {
  const [a, b] = [flatten(before), flatten(after)];
  return [...new Set([...Object.keys(a), ...Object.keys(b)])]
    .filter((name) => JSON.stringify(a[name]) !== JSON.stringify(b[name]))
    .sort()
    .map((name) => ({ name, label: OWN_LABELS[name] ?? settingLabel(name.replace(/^settings\./, '')), before: valueText(name, a[name]), after: valueText(name, b[name]) }));
}
