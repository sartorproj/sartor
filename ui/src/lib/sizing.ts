import { durationText } from './duration';
import { DASH } from './format';
import { parseResource } from './resourceUnits';

type Kind = 'select' | 'integer' | 'duration' | 'quantity' | 'ratio' | 'names' | 'object' | 'strategy';

/** A setting or guardrail: how it is called, shown and entered. */
export interface SizingField {
  /** As the API names it, with dots for what is nested. */
  path: string;
  label: string;
  hint?: string;
  kind: Kind;
  options?: ReadonlyArray<{ value: string; label: string }>;
  min?: number;
  max?: number;
  unit?: string;
  example?: string;
  /** In hours, for durations. */
  range?: [min: number, max: number];
}

const YES_NO = [
  { value: 'true', label: 'Yes' },
  { value: 'false', label: 'No' },
];

export const APPLY_WITH = [
  { value: 'pullRequest', label: 'A pull request' },
  { value: 'agent', label: 'The agent, without Git' },
];

export const SETTING_FIELDS: readonly SizingField[] = [
  {
    path: 'applyWith',
    label: 'Apply changes with',
    kind: 'select',
    options: APPLY_WITH,
    hint: 'The agent gives the values to running pods. It needs that right, and a cluster that can change running pods.',
  },
  {
    path: 'applyAutomatically',
    label: 'Without an approval',
    kind: 'select',
    options: [
      { value: 'true', label: 'Yes, what Sartor recommends' },
      { value: 'false', label: 'No, somebody approves each change' },
    ],
    hint: 'No if not set. With Yes, the agent applies each recommendation within the guardrails, one pod first, and undoes what isn’t good. Git gets the values in a pull request. Where the cluster can’t change running pods, there is only the pull request. What a person asks for still needs an approval.',
  },
  { path: 'strategy', label: 'Strategy', kind: 'strategy', hint: 'Only for workloads without a Tailoring. The others have a Fit Profile.' },
  { path: 'strategyParameters', label: 'Strategy parameters', kind: 'object', hint: 'As JSON. Needs a strategy.', example: '{"cpuPercentile": 95}' },
  {
    path: 'fitProfileMode',
    label: 'Strategy that suits the usage',
    kind: 'select',
    options: [
      { value: 'recommend', label: 'Only suggest it' },
      { value: 'auto', label: 'Use it' },
    ],
  },
  { path: 'fitProfileMinConfidence', label: 'Confidence needed to use it', kind: 'integer', min: 0, max: 100, unit: '%' },
  { path: 'analysisWindow', label: 'Analysis window', kind: 'duration', example: '7d', hint: 'How much usage to analyze' },
  { path: 'minChangePercent', label: 'Smallest change', kind: 'integer', min: 1, max: 100, unit: '%', hint: 'Smaller ones are not made' },
  { path: 'cooldownPeriod', label: 'Time between changes', kind: 'duration', example: '7d' },
  { path: 'excludeContainers', label: 'Containers to leave alone', kind: 'names', example: 'istio-proxy, log-agent', hint: 'Separated by commas' },
  { path: 'recommendationPolicy.memoryRequestPercentile', label: 'Memory request percentile', kind: 'integer', min: 50, max: 100 },
  {
    path: 'recommendationPolicy.limits.memory',
    label: 'Memory limit',
    kind: 'select',
    options: [
      { value: 'limit-equals-request', label: 'Same as the request' },
      { value: 'request-plus-headroom', label: 'Request plus headroom' },
    ],
  },
  { path: 'recommendationPolicy.limits.memoryHeadroomPercent', label: 'Memory limit headroom', kind: 'integer', min: 0, max: 1000, unit: '%' },
  {
    path: 'recommendationPolicy.limits.cpu',
    label: 'CPU limit',
    kind: 'select',
    options: [
      { value: 'no-limit', label: 'None' },
      { value: 'limit-ratio', label: 'A multiple of the request' },
    ],
  },
  { path: 'recommendationPolicy.limits.cpuLimitRatio', label: 'CPU limit multiple', kind: 'ratio', example: '1.5' },
  { path: 'recommendationPolicy.runtimeMemoryCap.enabled', label: 'Respect the memory cap of the runtime', kind: 'select', options: YES_NO },
  { path: 'recommendationPolicy.runtimeMemoryCap.overheadPercent', label: 'Overhead above that cap', kind: 'integer', min: 0, max: 1000, unit: '%' },
  { path: 'recommendationPolicy.runtimeMemoryCap.minOverhead', label: 'Least overhead above that cap', kind: 'quantity', example: '64Mi' },
  {
    path: 'autoscaling.utilizationTargets',
    label: 'Percentage targets of autoscalers',
    kind: 'select',
    options: [
      { value: 'keep', label: 'Keep' },
      { value: 'convert', label: 'Convert to fixed values' },
    ],
    hint: 'For HPA and KEDA. Converting changes the target in Git, in the same pull request as the requests. Where that isn’t possible, the percentage stays, and the page of the workload says why.',
  },
  {
    path: 'autoscaling.cpuRequestFloor',
    label: 'Lowest CPU request with a fixed target',
    kind: 'select',
    options: [
      { value: 'scalingPoint', label: 'The usage at which pods are added' },
      { value: 'usage', label: 'What the usage needs' },
    ],
    hint: 'For converted targets, and for those that were fixed before when it is set here. It never raises the request above the one now.',
  },
  {
    path: 'autoscaling.forecast',
    label: 'Forecast of the load',
    kind: 'select',
    options: [
      { value: 'off', label: 'Off' },
      { value: 'show', label: 'Only show it' },
      { value: 'write', label: 'Let KEDA scale on it' },
    ],
    hint: 'For workloads that KEDA scales on CPU. “Only show it” shows on the page of the workload whether pods could be started earlier. “Let KEDA scale on it” also proposes a trigger for the ScaledObject in a pull request, once the forecast has passed all checks. Nothing scales on the forecast before that is merged. It can only add pods. Needs write-back to Git and an agent with --forecast-bind-address. To stop scaling on it, choose “Only show it” and merge the pull request that takes the trigger out. With “Off”, this page doesn’t show any more whether the trigger is still there.',
  },
];

export const GUARDRAIL_FIELDS: readonly SizingField[] = [
  { path: 'minCPU', label: 'Lowest CPU request', kind: 'quantity', example: '50m' },
  { path: 'maxCPU', label: 'Highest CPU request', kind: 'quantity', example: '4' },
  { path: 'minMemory', label: 'Lowest memory request', kind: 'quantity', example: '64Mi' },
  { path: 'maxMemory', label: 'Highest memory request', kind: 'quantity', example: '8Gi' },
  { path: 'maxChangePercent', label: 'Largest change at once', kind: 'integer', min: 1, max: 99, unit: '%', hint: 'Up or down. Without one, the limit of the strategy or the Atelier counts, or else 50%' },
  { path: 'maxForecastErrorPercent', label: 'Largest average error of a forecast', kind: 'integer', min: 1, max: 50, unit: '%', hint: 'Without one, 20%. A forecast that has passed pauses only when it is more than 10 percentage points above.' },
  { path: 'maxForecastExtraPodHoursPercent', label: 'Most extra pod hours of a forecast', kind: 'integer', min: 1, max: 100, unit: '%', hint: 'Without one, 15%. A forecast that has passed pauses only when it is more than 10 percentage points above.' },
  { path: 'maxForecastAgeHours', label: 'How long KEDA uses a forecast', kind: 'integer', min: 1, max: 24, unit: ' h', hint: 'In hours, while the server or the metrics are away. Without one, 24 hours. After that, KEDA scales on the live load alone.' },
  { path: 'approval.required', label: 'Approval before a change', kind: 'select', options: YES_NO, hint: 'Then somebody with the role approver or admin has to approve the exact values. It is needed if any matching policy says so.' },
  { path: 'approval.allowSelf', label: 'Approve what one asked for', kind: 'select', options: YES_NO, hint: 'Whether the one who asked for a change can approve it. No if not set.' },
  { path: 'approval.expiresAfter', label: 'Time to use an approval', kind: 'duration', example: '24h', range: [1, 7 * 24], hint: 'From 1h to 7d, 24h if not set. After that, somebody has to approve again.' },
  { path: 'pullRequestOnly', label: 'Only pull requests', kind: 'select', options: YES_NO, hint: 'Yes keeps agents from applying changes, whatever other policies say' },
];

/** Only the agent can apply changes without an approval, while that somebody has to approve them holds for other policies too. */
export const withApplyWith = (drafts: Record<string, string>, applyWith: string): Record<string, string> => ({
  ...drafts,
  applyWith,
  ...(applyWith !== 'agent' && drafts.applyAutomatically === 'true' && { applyAutomatically: '' }),
});

const APPLYING_FIELDS: ReadonlySet<string> = new Set(['applyWith', 'applyAutomatically', 'pullRequestOnly']);

/** Leaves out what only matters with agents that apply changes, unless there is one or it is set already. */
export const usedFields = (fields: readonly SizingField[], applies: boolean, drafts: Drafts): SizingField[] => fields.filter((f) => applies || !APPLYING_FIELDS.has(f.path) || !!drafts[f.path]);

/** Only for servers with approvals. */
export const isApprovalField = (field: SizingField): boolean => field.path.startsWith('approval.');

const FIELDS = new Map([...SETTING_FIELDS, ...GUARDRAIL_FIELDS].map((f) => [f.path, f]));

/** The name in an answer, which can have "guardrails." before it. */
const fieldOf = (name: string) => FIELDS.get(name.replace(/^guardrails\./, ''));

export const settingLabel = (name: string): string => (name === 'writes' ? 'Changes' : (fieldOf(name)?.label ?? name));

export function settingValue(name: string, value: unknown): string {
  if (value === undefined || value === null || value === '') return DASH;
  if (name === 'writes' && typeof value === 'boolean') return value ? 'On' : 'Off';
  const field = fieldOf(name);
  if (field?.path === 'maxChangePercent' && Number(value) >= 100) return 'No limit';
  const option = field?.options?.find((o) => o.value === String(value));
  if (option) return option.label;
  if (field?.kind === 'duration') return durationText(String(value));
  if (typeof value === 'boolean') return value ? 'Yes' : 'No';
  if (Array.isArray(value)) return value.length === 0 ? 'None' : value.map((v) => (typeof v === 'object' ? JSON.stringify(v) : String(v))).join(', ');
  if (typeof value === 'object') return JSON.stringify(value);
  return `${value}${field?.unit ?? ''}`;
}

type Json = Record<string, unknown>;
const isObject = (value: unknown): value is Json => typeof value === 'object' && value !== null && !Array.isArray(value);

function read(from: unknown, path: string): unknown {
  return path.split('.').reduce<unknown>((at, key) => (isObject(at) ? at[key] : undefined), from);
}

/** Sets the value, or removes it with what is empty without it. */
function write(to: Json, [key, ...rest]: string[], value: unknown) {
  if (rest.length === 0) {
    if (value === undefined) delete to[key];
    else to[key] = value;
    return;
  }
  const child: Json = isObject(to[key]) ? { ...to[key] } : {};
  write(child, rest, value);
  if (Object.keys(child).length > 0) to[key] = child;
  else delete to[key];
}

/** The text in the form for each path; what isn't set is left out. */
export type Drafts = Record<string, string>;

export function draftsOf(fields: readonly SizingField[], from: unknown): Drafts {
  const drafts: Drafts = {};
  for (const { path, kind } of fields) {
    const value = read(from, path);
    if (value === undefined || value === null) continue;
    drafts[path] = kind === 'names' && Array.isArray(value) ? value.join(', ') : typeof value === 'object' ? JSON.stringify(value, null, 2) : String(value);
  }
  return drafts;
}

export const splitNames = (text: string): string[] => [...new Set(text.split(/[,\n]/).map((v) => v.trim()).filter(Boolean))];

const DURATION = /^(\d+(\.\d+)?(ms|s|m|h|d|w))+$/;

const HOURS: Record<string, number> = { ms: 1 / 3_600_000, s: 1 / 3600, m: 1 / 60, h: 1, d: 24, w: 168 };
const hours = (text: string) => [...text.matchAll(/(\d+(?:\.\d+)?)(ms|s|m|h|d|w)/g)].reduce((sum, [, n, unit]) => sum + Number(n) * HOURS[unit], 0);

function parse({ kind, min = 0, max = Infinity, unit = '', range }: SizingField, text: string): { value?: unknown; error?: string } {
  switch (kind) {
    case 'integer':
      return /^\d+$/.test(text) && Number(text) >= min && Number(text) <= max ? { value: Number(text) } : { error: `A whole number from ${min} to ${max}${unit}` };
    case 'duration':
      if (range && DURATION.test(text) && (hours(text) < range[0] || hours(text) > range[1])) return { error: 'From 1h to 7d' };
      return DURATION.test(text) && /[1-9]/.test(text) ? { value: text } : { error: 'A duration such as 7d or 36h' };
    case 'quantity':
      return parseResource(text) === undefined ? { error: 'A quantity such as 500m, 2 or 512Mi' } : { value: text };
    case 'ratio':
      return /^\d+(\.\d+)?$/.test(text) && Number(text) > 0 ? { value: text } : { error: 'A number such as 1.5' };
    case 'names':
      return { value: splitNames(text) };
    case 'object':
      try {
        const value: unknown = JSON.parse(text);
        if (isObject(value)) return { value };
      } catch {
        // The message is the same.
      }
      return { error: 'A JSON object such as {"cpuPercentile": 95}' };
    case 'select':
      return { value: text === 'true' ? true : text === 'false' ? false : text };
    case 'strategy':
      return { value: text };
  }
}

export interface Parsed<T> {
  value: T;
  /** By path. */
  errors: Record<string, string>;
}

/** The values of the form. What `base` has besides them stays, because newer servers have more settings. */
export function parseDrafts<T extends object>(fields: readonly SizingField[], drafts: Drafts, base: T): Parsed<T> {
  const value = { ...base } as Json;
  const errors: Record<string, string> = {};
  for (const field of fields) {
    const text = (drafts[field.path] ?? '').trim();
    const parsed = text === '' ? {} : parse(field, text);
    if (parsed.error) errors[field.path] = parsed.error;
    write(value, field.path.split('.'), parsed.value);
  }
  if (drafts.strategyParameters?.trim() && !drafts.strategy?.trim()) errors.strategyParameters ??= 'Needs a strategy';
  if (drafts.applyAutomatically === 'true' && drafts.applyWith !== 'agent') errors.applyAutomatically ??= 'Only when the agent applies the changes';
  for (const path of ['approval.allowSelf', 'approval.expiresAfter']) if (drafts[path]?.trim() && drafts['approval.required'] !== 'true') errors[path] ??= 'Only when an approval is needed';
  for (const [low, high] of [
    ['minCPU', 'maxCPU'],
    ['minMemory', 'maxMemory'],
  ]) {
    const [min, max] = [low, high].map((path) => parseResource(drafts[path]?.trim()));
    if (min !== undefined && max !== undefined && min > max) errors[high] ??= 'Less than the lowest';
  }
  return { value: value as T, errors };
}

/** Every value on its own, by its path. */
export function flatten(value: unknown, prefix = ''): Record<string, unknown> {
  if (!isObject(value)) return value === undefined ? {} : { [prefix]: value };
  // Parameters belong together, and only they have names that aren't from the API.
  if (prefix.endsWith('strategyParameters')) return { [prefix]: value };
  return Object.assign({}, ...Object.entries(value).map(([key, v]) => flatten(v, prefix ? `${prefix}.${key}` : key))) as Record<string, unknown>;
}
