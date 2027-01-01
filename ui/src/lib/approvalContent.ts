import { approvalState, exactTarget, isPullRequest, requestersText, rulesThatChanged, wayText, type Approval } from './approval';
import { exactValues, RESOURCES } from './exactValues';
import { actorText } from './changePhase';
import { editValue, isCalculated, otherLabel, partLabel } from './fileChanges';
import { when } from './format';
import type { Schemas } from './v2/client';

type Change = Schemas['Change'];

export const resourceName = (name: string): string => (Object.hasOwn(RESOURCES, name) ? RESOURCES[name as keyof typeof RESOURCES] : name);

export interface ShownTarget extends Omit<Schemas['ScalingTargetEdit'], 'from' | 'to'> {
  /** What is replaced. A target with another value stays as it is. */
  from: string;
  to: string;
}

/** Every scaling target that is written: all that the approval has, and those of the change that it doesn't have. */
export function scalingTargets(change: Change): ShownTarget[] {
  const shown = (change.approval?.scalingTargets ?? []).map(({ from, to, ...t }): ShownTarget => ({ ...t, from: from.map(exactTarget).join(' or ') || 'unknown', to: exactTarget(to) }));
  const key = (t: Pick<ShownTarget, 'kind' | 'name' | 'resource' | 'container'>) => JSON.stringify([t.kind, t.name, t.resource, t.container ?? '']);
  const known = new Set(shown.map(key));
  const converted = (change.autoscaling?.targets ?? []).map(({ autoscaler, resource, container, before, after }): ShownTarget => ({ ...autoscaler, resource, container, from: exactTarget(before), to: exactTarget(after) }));
  return [...shown, ...converted.filter((t) => !known.has(key(t)))];
}

export const targetLabel = (t: Pick<ShownTarget, 'kind' | 'name' | 'resource' | 'container'>): string =>
  `${t.kind} ${t.name}, ${t.resource === 'memory' ? 'memory' : resourceName(t.resource)}${t.container ? ` of the container ${t.container}` : ''}`;

const PROVIDERS: Record<string, string> = { github: 'GitHub', gitlab: 'GitLab', bitbucket: 'Bitbucket' };
const TYPES: Record<string, string> = { raw: 'Kubernetes manifest', helm: 'Helm values', kustomize: 'Kustomize', 'flux-helmrelease': 'Flux HelmRelease', 'flux-kustomization': 'Flux Kustomization' };
const named = (names: Record<string, string>, value: string) => (Object.hasOwn(names, value) ? names[value] : value);

export interface Place {
  label: string;
  value: string;
  /** A name or a path, as it is in Git. */
  code: boolean;
}

/** Where the values are written, as far as the server says it. */
export function places(change: Change): Place[] {
  const a = change.approval;
  if (!a) return [];
  const out: Place[] = [];
  const add = (label: string, value: string | undefined, code = true) => value && out.push({ label, value, code });
  if (a.provider) add('Provider', named(PROVIDERS, a.provider), false);
  add('Repository', a.repository);
  if (a.branch) add('Branch', a.branch);
  else if (isPullRequest(a)) add('Branch', 'The default branch', false);
  add('Written to the branch', a.headBranch);
  add('File', a.path);
  if (a.writeBackType) add('Kind of file', named(TYPES, a.writeBackType), false);
  add('Path in the Helm values', a.helmValuePath);
  for (const [container, path] of Object.entries(a.containerPaths ?? {})) add(`Path for ${container}`, path);
  const { flux, autoscalerFile: scaling } = a;
  add('Flux object', [flux?.namespace, flux?.name].filter(Boolean).join('/'));
  if (flux?.valuesConfigMap) add('Values in the ConfigMap', [flux.valuesConfigMap.name, flux.valuesConfigMap.key].filter(Boolean).join(', '));
  add('File with the scaling targets', scaling?.path ?? (scalingTargets(change).length > 0 ? change.autoscaling?.path : undefined));
  add('Path of the scaling targets', scaling?.helmValuePath);
  return out;
}

/** The fields that this page shows or doesn't need to show. `true` is for everything below it. */
type Shape = true | { [field: string]: Shape };

const TARGET_VALUE: Shape = { averageUtilization: true, averageValue: true };
const APPROVAL: Record<keyof Approval, Shape> = {
  state: true,
  digest: true,
  applyWith: true,
  repository: true,
  branch: true,
  path: true,
  pullRequest: true,
  requesters: true,
  requesterUnknown: true,
  allowSelf: true,
  automatic: true,
  policies: true,
  requestedAt: true,
  expiresAt: true,
  decision: true,
  endedAt: true,
  message: true,
  mayDecide: true,
  ruleChanges: { policy: true, deleted: true, at: true, by: true },
  scalingTargets: { kind: true, name: true, resource: true, container: true, from: TARGET_VALUE, to: TARGET_VALUE },
  verticalPodAutoscalers: { name: true, container: true, minAllowed: true, maxAllowed: true },
  fileChanges: { path: true, object: { kind: true, name: true, namespace: true }, document: true, field: true, from: true, to: true, openPullRequest: true, otherObject: { kind: true, name: true, namespace: true } },
  hiddenFileChanges: true,
  alignedResources: true,
  provider: true,
  headBranch: true,
  writeBackType: true,
  helmValuePath: true,
  containerPaths: true,
  flux: { name: true, namespace: true, valuesConfigMap: { name: true, key: true } },
  autoscalerFile: { path: true, helmValuePath: true },
};
const WRITTEN: Shape = { name: true, requests: true, limits: true };

export interface UnknownField {
  field: string;
  value: string;
}

function unknownIn(value: unknown, shape: Shape, at: string): UnknownField[] {
  if (shape === true || value === null || typeof value !== 'object') return [];
  if (Array.isArray(value)) return value.flatMap((v) => unknownIn(v, shape, at));
  return Object.entries(value).flatMap(([name, inner]) => {
    if (inner === undefined) return [];
    const field = at ? `${at}.${name}` : name;
    return Object.hasOwn(shape, name) ? unknownIn(inner, shape[name], field) : [{ field, value: JSON.stringify(inner) }];
  });
}

/** What a newer server sends about the approval and this page doesn't know. */
export const unknownFields = (change: Change): UnknownField[] => [...unknownIn(change.approval, APPROVAL, ''), ...unknownIn(change.written, WRITTEN, 'written')];

export interface Difference {
  what: string;
  before: string;
  after: string;
}

/** Everything that somebody approves or has to know for it, by its label. */
function content(change: Change): Map<string, string> {
  const a = change.approval;
  const out = new Map<string, string>();
  const add = (label: string, value: string) => out.set(label, out.has(label) ? `${out.get(label)}, ${value}` : value);
  if (!a) return out.set('State', 'No approval is needed');
  add('State', approvalState(a.state).label);
  for (const { container, values } of exactValues(change)) for (const v of values) add(`${v.what} of ${container}`, v.after === undefined ? `${v.before}, stays as it is` : `from ${v.before} to ${v.after}`);
  for (const t of scalingTargets(change)) add(targetLabel(t), `from ${t.from} to ${t.to}`);
  for (const v of a.verticalPodAutoscalers ?? []) {
    for (const [bound, values] of [['Minimum', v.minAllowed], ['Maximum', v.maxAllowed]] as const) {
      for (const [resource, value] of Object.entries(values ?? {})) add(`${bound} of the VerticalPodAutoscaler ${v.name} for ${v.container}, ${resourceName(resource)}`, value);
    }
  }
  for (const e of a.fileChanges) {
    const where = [e.path, partLabel(e), e.field, e.otherObject && `for ${otherLabel(e.otherObject)}`].filter(Boolean).join(', ');
    const from = e.from === undefined ? 'nothing' : editValue(e.from);
    // The new value of a calculated one is compared above.
    const what = isCalculated(change, e) ? `replaces ${from}` : `from ${from} to ${e.to === undefined ? 'nothing' : editValue(e.to)}`;
    add(`${where}${e.openPullRequest ? ', in the open pull request' : ''}`, what);
  }
  if (a.hiddenFileChanges) add('Something that you can\u2019t see', 'changes too');
  if (a.alignedResources?.length) add('Calculated for a target in percent', a.alignedResources.map(resourceName).join(', '));
  add('Applied with', wayText(a) ?? a.applyWith);
  for (const p of places(change)) add(p.label, p.value);
  if (isPullRequest(a)) add('Pull request', a.pullRequest ? `Updates #${a.pullRequest.number}` : 'A new one');
  add('Asked for by', requestersText(change) ?? 'Sartor itself');
  add('Asked for with a credential whose person isn\u2019t known', a.requesterUnknown ? 'yes' : 'no');
  add('Whoever asked can approve it', a.allowSelf ? 'yes' : 'no');
  for (const r of rulesThatChanged(a.ruleChanges)) add(r.policy === undefined ? 'The override' : `The policy ${r.policy}`, r.newest);
  for (const p of a.policies) add(`Required by ${p.name}`, `as ${actorText(p.updatedBy)} changed it on ${when(p.updatedAt)}`);
  for (const u of unknownFields(change)) add(u.field, u.value);
  return out;
}

/** What is another one in the change that the server has now. */
export function differences(shown: Change, latest: Change): Difference[] {
  const [old, now] = [content(shown), content(latest)];
  // Without an approval there is nothing else to compare.
  const labels = latest.approval ? new Set([...old.keys(), ...now.keys()]) : ['State'];
  return [...labels].filter((l) => old.get(l) !== now.get(l)).map((what) => ({ what, before: old.get(what) ?? 'none', after: now.get(what) ?? 'none' }));
}
