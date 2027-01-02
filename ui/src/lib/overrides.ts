import { EMPTY_WRITE_BACK, valuePathsMissing, writeBackErrors, writeBackOf, type WriteBackErrors, type WriteBackInput, type WriteBackType } from './generatorYaml';
import { APPLY_WITH, draftsOf, parseDrafts, SETTING_FIELDS, type Drafts, type SizingField } from './sizing';
import { omit } from './utils';
import type { Schemas } from './v2/client';

export type Override = Schemas['Override'];
export type OverrideInput = Schemas['OverrideInput'];

/** An override can keep a workload with pull requests or approvals. Only a policy can let an agent apply its changes. */
const ONLY: Record<string, Pick<SizingField, 'options' | 'hint'>> = {
  applyWith: { options: APPLY_WITH.filter((o) => o.value === 'pullRequest'), hint: 'Only a policy can let the agent apply changes' },
  applyAutomatically: { options: [{ value: 'false', label: 'No, somebody approves each change' }], hint: 'Only a policy can allow changes without an approval' },
};
export const OVERRIDE_FIELDS: readonly SizingField[] = SETTING_FIELDS.map((f) => ({ ...f, ...ONLY[f.path] }));

export interface OverrideDraft {
  reason: string;
  paused: boolean;
  settings: Drafts;
  /** Whether the override names the file in Git. */
  hasFile: boolean;
  file: WriteBackInput;
  branch: string;
}

/** An override as it is written: without what only the server sets. */
export function overrideInput(o: Override): OverrideInput {
  return omit(o, 'workload', 'revision', 'createdAt', 'updatedAt', 'createdBy', 'updatedBy');
}

function fileDraft(w: Schemas['WriteBack'] | undefined): WriteBackInput {
  if (!w) return EMPTY_WRITE_BACK;
  return {
    repository: w.repository,
    filePath: w.path,
    writeBackType: w.type as WriteBackType,
    severalContainers: !!w.containers?.length,
    helmValuePath: w.helmValuePath ?? '',
    containerPaths: w.containers?.length ? w.containers : EMPTY_WRITE_BACK.containerPaths,
    fluxName: w.flux?.name ?? '',
    fluxNamespace: w.flux?.namespace ?? '',
    valuesConfigMap: w.flux?.valuesConfigMap?.name ?? '',
    valuesKey: w.flux?.valuesConfigMap?.key ?? '',
    autoscalerPath: w.autoscaler?.path ?? '',
    autoscalerValuePath: w.autoscaler?.helmValuePath ?? '',
  };
}

export const overrideDraft = (o?: Override): OverrideDraft => ({
  reason: o?.reason ?? '',
  paused: o?.paused ?? false,
  settings: draftsOf(OVERRIDE_FIELDS, o?.settings),
  hasFile: !!o?.writeBack,
  file: fileDraft(o?.writeBack),
  branch: o?.writeBack?.branch ?? '',
});

export interface ParsedOverride {
  input: OverrideInput;
  settings: Record<string, string>;
  file: WriteBackErrors;
  /** Something the file needs is empty. */
  fileMissing: boolean;
  reason?: string;
  valid: boolean;
}

/** What the form says, on top of the override it started from. */
export function parseOverride(draft: OverrideDraft, base?: Override): ParsedOverride {
  const settings = parseDrafts(OVERRIDE_FIELDS, draft.settings, base?.settings ?? {});
  const file = draft.hasFile ? writeBackErrors(draft.file) : {};
  const fileMissing = draft.hasFile && (!draft.file.repository.trim() || !draft.file.filePath.trim() || valuePathsMissing(draft.file));
  const reason = draft.reason.length > 1000 ? 'At most 1000 characters' : undefined;
  const kept: Partial<OverrideInput> = base ? omit(overrideInput(base), 'reason', 'writeBack') : {};
  const writeBack = base?.writeBack;
  const trimmed = Object.fromEntries(Object.entries(draft.file).map(([k, v]) => [k, typeof v === 'string' ? v.trim() : v])) as unknown as WriteBackInput;
  const input: OverrideInput = {
    ...kept,
    ...(draft.reason.trim() && { reason: draft.reason.trim() }),
    paused: draft.paused,
    settings: settings.value,
    ...(draft.hasFile && {
      writeBack: {
        ...(writeBackOf(trimmed) as unknown as Schemas['WriteBack']),
        ...(draft.branch.trim() && { branch: draft.branch.trim() }),
        ...(writeBack?.includeInitContainers !== undefined && { includeInitContainers: writeBack.includeInitContainers }),
      },
    }),
  };
  return { input, settings: settings.errors, file, fileMissing, reason, valid: Object.keys(settings.errors).length === 0 && Object.keys(file).length === 0 && !fileMissing && !reason };
}
