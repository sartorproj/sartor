import { parseQuantity } from './quantity';
import type { Schemas } from './v2/client';

type Change = Schemas['Change'];
export type FileChange = Schemas['FileChange'];

export interface ShownEdit {
  field: string;
  from?: string;
  to?: string;
  /** It isn't one of the values that Sartor calculated, but comes with them. */
  follows: boolean;
  /** The other workload that it is for, for example because both use the same YAML anchor. */
  other?: string;
}

/** What changes in one manifest, or in one document of a file. */
export interface EditedPart {
  /** Absent for a file that isn't a manifest, such as Helm values. */
  label?: string;
  edits: ShownEdit[];
}

export interface EditedFile {
  path: string;
  parts: EditedPart[];
}

const unquoted = (value: string) => value.replace(/^"(.*)"$/, '$1');

function sameValue(a: string | undefined, b: string | undefined): boolean {
  if (a === undefined || b === undefined) return a === b;
  const [x, y] = [parseQuantity(unquoted(a)), parseQuantity(unquoted(b))];
  return unquoted(a) === unquoted(b) || (x !== undefined && x === y);
}

const itemName = (name: string) => name.replace(/^"(.*)"$/, '$1');

/** What comes before the path of Helm values: nothing, or where a HelmRelease or a ConfigMap has them. */
const VALUES_START = /^(?:spec\.values\.|data(?:\.[\w-]+|\["[^"]+"\])\.)?/;

/** Whether `field` is exactly `path` below the start of the Helm values. `worker.api.resources` isn't `api.resources`. */
const inValues = (field: string, path: string) => field === path || field.replace(VALUES_START, '') === path;

/** The requests and limits of the workload, with the calculated value. */
function isWritten({ workload, written, approval }: Change, { path, object, field, to }: FileChange): boolean {
  if (path !== approval?.path) return false;
  const own = /(?:^|\.)(?:containers|initContainers)\[name=("[^"]+"|[^,\]]+)\]\.resources\.(requests|limits)(?:\.([\w-]+)|\["([^"]+)"\])$/.exec(field);
  if (own) {
    const patched = /\.patch\[([^/\]]+)\/(?:[^/\]]+\/)?([^\]]+)\]\./.exec(field);
    const [kind, name] = patched ? [patched[1], patched[2]] : [object?.kind, object?.name];
    if (kind !== workload.kind || name !== workload.name) return false;
    const resources = written.find((c) => c.name === itemName(own[1]))?.[own[2] as 'requests' | 'limits'] as Record<string, string | undefined> | undefined;
    const value = resources?.[own[3] ?? own[4]];
    return value !== undefined && sameValue(value, to);
  }
  const paths = { ...approval.containerPaths, ...(approval.helmValuePath && written.length === 1 && { [written[0].name]: approval.helmValuePath }) };
  return written.some((c) =>
    (['requests', 'limits'] as const).some((kind) =>
      Object.entries(c[kind] ?? {}).some(([resource, value]) => !!paths[c.name] && [`.${resource}`, `["${resource}"]`].some((end) => inValues(field, `${paths[c.name]}.${kind}${end}`)) && sameValue(value, to)),
    ),
  );
}

/** A target that is replaced together with the requests, as the approval lists it. */
function isTarget({ approval }: Change, { path, object, field, to }: FileChange): boolean {
  const file = approval?.autoscalerFile;
  return (approval?.scalingTargets ?? []).some((t) => {
    const list = file?.helmValuePath;
    if (list ? path !== (file.path ?? approval?.path) : object?.kind !== t.kind || object?.name !== t.name) return false;
    const rest = list ? field.replace(VALUES_START, '') : field;
    const start = [list, 'spec.metrics', 'spec.triggers'].find((s) => s && rest.startsWith(`${s}[`));
    if (!start) return false;
    const item = rest.slice(start.length + 1, rest.indexOf(']', start.length)).split(',').map((part) => part.split('='));
    const last = rest.slice(rest.lastIndexOf('.') + 1);
    const fits = /^(type|metricType)$/.test(last)
      ? to === (t.to.averageValue === undefined ? 'Utilization' : 'AverageValue')
      : /^(averageUtilization|averageValue|value)$/.test(last) && (to === undefined || [t.to.averageUtilization, t.to.averageValue].some((v) => v !== undefined && sameValue(String(v), to)));
    if (!fits) return false;
    const is = (key: string) => item.find(([k]) => k === key)?.[1];
    return (is('name') === t.resource || is('type') === t.resource) && (is('container') === undefined ? !t.container : itemName(is('container')!) === t.container);
  });
}

/** A bound that Sartor calculated. The other bounds only move because they would be in the way. */
function isBound({ approval }: Change, { object, field, to }: FileChange): boolean {
  if (object?.kind !== 'VerticalPodAutoscaler') return false;
  const found = /containerPolicies\[containerName=("[^"]+"|[^\]]+)\]\.(minAllowed|maxAllowed)\.([\w-]+)$/.exec(field);
  if (!found) return false;
  const bounds = approval?.verticalPodAutoscalers?.find((v) => v.name === object.name && v.container === itemName(found[1]));
  const value = bounds?.[found[2] as 'minAllowed' | 'maxAllowed']?.[found[3] as 'cpu' | 'memory'];
  return value !== undefined && sameValue(value, to);
}

/** Only what is surely one of the values above counts. Everything else has to be noticed. */
export const isCalculated = (change: Change, edit: FileChange): boolean => !edit.otherObject && (isWritten(change, edit) || isTarget(change, edit) || isBound(change, edit));

/**
 * With the code of characters that can't be seen, or that change the direction of the text around them, so
 * that a value can't look like another one.
 */
export const visible = (text: string): string =>
  text.replace(/[\p{Cc}\p{Cf}\p{Zl}\p{Zp}\p{Default_Ignorable_Code_Point}]|(?! )\p{Zs}/gu, (c) => (c === '\n' ? '\\n' : c === '\t' ? '\\t' : `\\u{${c.codePointAt(0)!.toString(16)}}`));

/** The file can leave out any part of it. */
export const otherLabel = ({ kind, name, namespace }: NonNullable<FileChange['otherObject']>): string =>
  visible(`${kind ?? 'Something'} ${name ?? 'without a name'}${namespace ? ` in ${namespace}` : ''}`);

export const partLabel = ({ object, document }: Pick<FileChange, 'object' | 'document'>): string | undefined =>
  [object && visible(`${object.kind} ${object.name}${object.namespace ? ` in ${object.namespace}` : ''}`), document !== undefined && `document ${document}`].filter(Boolean).join(', ') || undefined;

/** Every value that changes in Git by file and object, in the order of the server. */
export function editedFiles(change: Change, edits: FileChange[]): EditedFile[] {
  const files = new Map<string, Map<string, EditedPart>>();
  for (const e of edits) {
    const parts = files.get(e.path) ?? new Map<string, EditedPart>();
    files.set(e.path, parts);
    const label = partLabel(e);
    const part = parts.get(label ?? '') ?? { label, edits: [] };
    parts.set(label ?? '', part);
    part.edits.push({ field: e.field, from: e.from, to: e.to, follows: !isCalculated(change, e), ...(e.otherObject && { other: otherLabel(e.otherObject) }) });
  }
  return [...files].map(([path, parts]) => ({ path, parts: [...parts.values()] }));
}

/** A value as it is in the file. An empty text would be invisible. */
export const editValue = (value: string): string => (value === '' ? '""' : visible(value));
