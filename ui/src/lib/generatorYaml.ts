import { DURATION, OBJECT_NAME, OBJECT_NAME_HINT } from './atelierYaml';
import { DEFAULT_MIN_CONFIDENCE } from './profileRecommendation';
import { toYaml, type YamlValue } from './yaml';

const MISSING = '# Please fill in all required fields (marked with *)';

export interface FitProfileInput {
  name: string;
  namespace: string;
  strategy: string;
  displayName: string;
  description: string;
  /** JSON */
  parameters: string;
}

/** The FitProfile as YAML, or a comment that says what is missing. */
export function fitProfileYaml(input: FitProfileInput): string {
  const [name, namespace] = [input.name.trim(), input.namespace.trim()];
  if (!name || !namespace || !input.strategy) return MISSING;
  let parameters: { [key: string]: YamlValue };
  try {
    parameters = JSON.parse(input.parameters || '{}');
  } catch {
    return '# Invalid JSON in parameters field. Please check your JSON syntax.';
  }
  return toYaml({
    apiVersion: 'autoscaling.sartorproj.io/v1alpha1',
    kind: 'FitProfile',
    metadata: { name, namespace },
    spec: {
      strategy: input.strategy,
      displayName: input.displayName.trim() || undefined,
      description: input.description.trim() || undefined,
      parameters,
    },
  });
}

/** The write-back types in the order of the form; the values are those of the CRD. */
export const WRITE_BACK_TYPES = ['raw', 'helm', 'kustomize', 'flux-helmrelease', 'flux-kustomization'] as const;
export type WriteBackType = (typeof WRITE_BACK_TYPES)[number];

export interface WriteBackInput {
  repository: string;
  filePath: string;
  writeBackType: WriteBackType;
  /** Each container has its own value path; otherwise helmValuePath is the only one. */
  severalContainers: boolean;
  helmValuePath: string;
  containerPaths: Array<{ name: string; valuePath: string }>;
  fluxName: string;
  fluxNamespace: string;
  valuesConfigMap: string;
  valuesKey: string;
  /** Where the HPA or ScaledObject is, when it isn't in the file of the resources. */
  autoscalerPath: string;
  autoscalerValuePath: string;
}

export const EMPTY_WRITE_BACK: WriteBackInput = {
  repository: '',
  filePath: '',
  writeBackType: 'raw',
  severalContainers: false,
  helmValuePath: '',
  containerPaths: [{ name: '', valuePath: '' }],
  fluxName: '',
  fluxNamespace: '',
  valuesConfigMap: '',
  valuesKey: '',
  autoscalerPath: '',
  autoscalerValuePath: '',
};

/** The limit of the CRD. */
export const MAX_CONTAINER_PATHS = 64;

export const hasHelmValues = (type: WriteBackType) => type === 'helm' || type === 'flux-helmrelease';
export const isFluxType = (type: WriteBackType) => type === 'flux-helmrelease' || type === 'flux-kustomization';

export interface TailoringInput extends WriteBackInput {
  name: string;
  namespace: string;
  targetKind: string;
  targetName: string;
  fitProfileName: string;
  fitProfileNamespace: string;
  profileMode: string;
  minConfidence: string;
  analysisWindow: string;
  paused: boolean;
}

export type WriteBackErrors = Partial<
  Record<'helmValuePath' | 'containerPaths' | 'fluxName' | 'fluxNamespace' | 'valuesConfigMap' | 'valuesKey' | 'autoscalerValuePath', string>
>;
export type TailoringErrors = WriteBackErrors & Partial<Record<'minConfidence' | 'analysisWindow', string>>;

const CONTAINER_NAME = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;
const CONFIG_MAP_KEY = /^[A-Za-z0-9._-]{1,253}$/;
// Sartor takes the keys of a path as they are, unless it goes through a list.
const LIST_STEP = String.raw`[A-Za-z_-][A-Za-z0-9_-]*(\[name=[a-z0-9]([a-z0-9.-]*[a-z0-9])?\])?`;
const LIST_PATH = new RegExp(String.raw`^${LIST_STEP}(\.${LIST_STEP})*$`);

function valuePathError(path: string, example = 'deployment.resources'): string | undefined {
  if (!path.includes('[')) return path.split('.').some((key) => !key) ? `A path such as ${example}, without empty parts` : undefined;
  if (!LIST_PATH.test(path)) return 'Select an item of a list by its name, as in nodeSets[name=data].resources';
  return path.endsWith(']') ? 'Must end with a key, as in nodeSets[name=data].resources' : undefined;
}

function repeated(values: string[]): string | undefined {
  return values.find((v, i) => v && values.indexOf(v) !== i);
}

function containerPathsError(rows: WriteBackInput['containerPaths']): string | undefined {
  const names = rows.map((r) => r.name.trim());
  const paths = rows.map((r) => r.valuePath.trim());
  const name = names.find((n) => n && !CONTAINER_NAME.test(n));
  if (name) return `${name} is not the name of a container: lowercase letters, digits and dashes only`;
  const path = paths.find((p) => p && valuePathError(p));
  if (path) return `${path}: ${valuePathError(path)}`;
  const twice = repeated(names);
  if (twice) return `The container ${twice} is listed twice`;
  const shared = repeated(paths);
  return shared && `Two containers have the path ${shared}; each needs its own`;
}

/** Problems with the values that are filled in, for the fields the type has. */
export function writeBackErrors(input: WriteBackInput): WriteBackErrors {
  const errors: WriteBackErrors = {};
  const check = (key: keyof WriteBackErrors, error: string | undefined) => {
    if (error) errors[key] = error;
  };
  const objectName = (value: string) => (value.trim() && !OBJECT_NAME.test(value.trim()) ? OBJECT_NAME_HINT : undefined);
  if (hasHelmValues(input.writeBackType)) {
    const path = input.helmValuePath.trim();
    if (input.severalContainers) check('containerPaths', containerPathsError(input.containerPaths));
    else check('helmValuePath', path ? valuePathError(path) : undefined);
    const autoscaler = input.autoscalerValuePath.trim();
    if (autoscaler) check('autoscalerValuePath', valuePathError(autoscaler, 'autoscaling.metrics'));
  }
  if (isFluxType(input.writeBackType)) {
    check('fluxName', objectName(input.fluxName));
    check('fluxNamespace', objectName(input.fluxNamespace));
  }
  if (input.writeBackType === 'flux-helmrelease') {
    check('valuesConfigMap', objectName(input.valuesConfigMap));
    const key = input.valuesKey.trim();
    if (key) check('valuesKey', !input.valuesConfigMap.trim() ? 'Needs the name of the ConfigMap' : CONFIG_MAP_KEY.test(key) ? undefined : 'Letters, digits and . _ - only');
  }
  return errors;
}

/** Values the CRD or Sartor refuses, or that Sartor accepts although it cannot read them. */
export function tailoringErrors(input: WriteBackInput & Pick<TailoringInput, 'profileMode' | 'minConfidence' | 'analysisWindow'>): TailoringErrors {
  const errors: TailoringErrors = writeBackErrors(input);
  const confidence = input.minConfidence.trim();
  if (input.profileMode === 'auto' && confidence && !(/^\d+$/.test(confidence) && Number(confidence) <= 100)) {
    errors.minConfidence = 'A whole number from 0 to 100';
  }
  // The CRD takes any string, but one that is not a Go duration, such as 7d, breaks the server's list of Tailorings.
  const window = input.analysisWindow.trim();
  if (window && !(DURATION.test(window) && /[1-9]/.test(window))) {
    errors.analysisWindow = 'A duration in hours, minutes or seconds, such as 168h for 7 days';
  }
  return errors;
}

export function valuePathsMissing(input: WriteBackInput): boolean {
  if (!hasHelmValues(input.writeBackType)) return false;
  return input.severalContainers
    ? input.containerPaths.length === 0 || input.containerPaths.some((c) => !c.name.trim() || !c.valuePath.trim())
    : !input.helmValuePath;
}

/** spec.writeBack with only the fields its type has: the CRD refuses the others, and older servers do not know them. */
export function writeBackOf(input: WriteBackInput): { [key: string]: YamlValue } {
  const type = input.writeBackType;
  const several = hasHelmValues(type) && input.severalContainers;
  const flux = {
    name: input.fluxName || undefined,
    namespace: input.fluxNamespace || undefined,
    valuesConfigMap: type === 'flux-helmrelease' && input.valuesConfigMap ? { name: input.valuesConfigMap, key: input.valuesKey || undefined } : undefined,
  };
  const autoscaler = { path: input.autoscalerPath || undefined, helmValuePath: (hasHelmValues(type) && input.autoscalerValuePath) || undefined };
  return {
    repository: input.repository,
    path: input.filePath,
    type,
    helmValuePath: hasHelmValues(type) && !several ? input.helmValuePath : undefined,
    containers: several ? input.containerPaths.map((c) => ({ name: c.name.trim(), valuePath: c.valuePath.trim() })) : undefined,
    flux: isFluxType(type) && Object.values(flux).some(Boolean) ? flux : undefined,
    autoscaler: Object.values(autoscaler).some(Boolean) ? autoscaler : undefined,
  };
}

/** The Tailoring as YAML, or a comment that says what is missing. */
export function tailoringYaml(raw: TailoringInput): string {
  const input = Object.fromEntries(Object.entries(raw).map(([k, v]) => [k, typeof v === 'string' ? v.trim() : v])) as unknown as TailoringInput;
  const required = [input.name, input.namespace, input.targetName, input.fitProfileName, input.repository, input.filePath];
  if (required.some((v) => !v) || valuePathsMissing(input)) return MISSING;
  if (Object.keys(tailoringErrors(input)).length > 0) return '# Please correct the fields marked in red';

  // recommend is the default, and older servers do not know the field.
  const auto = input.profileMode === 'auto';
  const minConfidence = input.minConfidence === '' ? DEFAULT_MIN_CONFIDENCE : Number(input.minConfidence);
  return toYaml({
    apiVersion: 'autoscaling.sartorproj.io/v1alpha1',
    kind: 'Tailoring',
    metadata: { name: input.name, namespace: input.namespace },
    spec: {
      target: { kind: input.targetKind, name: input.targetName },
      fitProfileRef: {
        name: input.fitProfileName,
        namespace: input.fitProfileNamespace && input.fitProfileNamespace !== input.namespace ? input.fitProfileNamespace : undefined,
      },
      fitProfileMode: auto ? 'auto' : undefined,
      fitProfileMinConfidence: auto && minConfidence !== DEFAULT_MIN_CONFIDENCE ? minConfidence : undefined,
      writeBack: writeBackOf(input),
      analysisWindow: input.analysisWindow || undefined,
      paused: input.paused,
    },
  });
}
