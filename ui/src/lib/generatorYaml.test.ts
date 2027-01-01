import { describe, expect, test } from 'bun:test';
import { EMPTY_WRITE_BACK, fitProfileYaml, tailoringErrors, tailoringYaml, type FitProfileInput, type TailoringInput } from './generatorYaml';

const profile: FitProfileInput = { name: 'example', namespace: 'apps', strategy: 'percentile', displayName: '', description: '', parameters: '{}' };
const tailoring: TailoringInput = {
  name: 'example-api',
  namespace: 'apps',
  targetKind: 'Deployment',
  targetName: 'example-api',
  fitProfileName: 'balanced',
  fitProfileNamespace: 'apps',
  profileMode: 'recommend',
  minConfidence: '80',
  ...EMPTY_WRITE_BACK,
  repository: 'https://github.com/example/platform.git',
  filePath: 'apps/example-api.yaml',
  analysisWindow: '168h',
  paused: false,
};
const spec = (patch: Partial<TailoringInput>) => (Bun.YAML.parse(tailoringYaml({ ...tailoring, ...patch })) as { spec: Record<string, unknown> }).spec;

describe('fitProfileYaml', () => {
  test('keeps quotes, line breaks and nested parameters', () => {
    const parameters = { method: 'fft', steps: [1, 2], nested: { list: ['a: b'], on: true } };
    const yaml = fitProfileYaml({ ...profile, displayName: 'Say "steady"', description: 'Buffers: 10%\nfor quiet workloads', parameters: JSON.stringify(parameters) });
    expect(Bun.YAML.parse(yaml)).toMatchObject({ spec: { displayName: 'Say "steady"', description: 'Buffers: 10%\nfor quiet workloads', parameters } });
  });

  test('says what is missing', () => {
    expect(fitProfileYaml({ ...profile, name: ' ' })).toStartWith('# Please fill in');
    expect(fitProfileYaml({ ...profile, parameters: '{' })).toStartWith('# Invalid JSON');
  });
});

describe('tailoringYaml', () => {
  test('leaves out fields older servers do not know', () => {
    expect(tailoringYaml(tailoring)).toBe(`apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Tailoring
metadata:
  name: example-api
  namespace: apps
spec:
  target:
    kind: Deployment
    name: example-api
  fitProfileRef:
    name: balanced
  writeBack:
    repository: https://github.com/example/platform.git
    path: apps/example-api.yaml
    type: raw
  analysisWindow: 168h
  paused: false
`);
  });

  test('automatic profile mode, with the confidence only when it is not the default', () => {
    expect(spec({ profileMode: 'auto' })).toMatchObject({ fitProfileMode: 'auto' });
    expect(spec({ profileMode: 'auto' })).not.toHaveProperty('fitProfileMinConfidence');
    expect(spec({ profileMode: 'auto', minConfidence: '' })).not.toHaveProperty('fitProfileMinConfidence');
    expect(spec({ profileMode: 'auto', minConfidence: '0' })).toHaveProperty('fitProfileMinConfidence', 0);
  });

  test('names of digits and paths with YAML characters stay strings', () => {
    expect(spec({ targetName: '456', filePath: 'apps/a: b #1.yaml' })).toMatchObject({ target: { name: '456' }, writeBack: { path: 'apps/a: b #1.yaml' } });
  });

  test('an empty analysis window leaves the default to Sartor', () => {
    expect(spec({ analysisWindow: '' })).not.toHaveProperty('analysisWindow');
  });

  test('refuses values Sartor cannot use', () => {
    for (const analysisWindow of ['7d', '0h', '-5h', '168']) {
      expect(tailoringErrors({ ...tailoring, analysisWindow })).toHaveProperty('analysisWindow');
      expect(tailoringYaml({ ...tailoring, analysisWindow })).toStartWith('# Please correct');
    }
    for (const minConfidence of ['140', '72.6', '-1']) {
      expect(tailoringErrors({ ...tailoring, profileMode: 'auto', minConfidence })).toHaveProperty('minConfidence');
      expect(tailoringErrors({ ...tailoring, minConfidence })).toEqual({});
    }
    expect(tailoringErrors({ ...tailoring, analysisWindow: '1h30m' })).toEqual({});
  });
});

describe('write-back', () => {
  const files = { repository: 'https://github.com/example/platform.git', path: 'apps/example-api.yaml' };
  const everything: Partial<TailoringInput> = {
    helmValuePath: ' api.resources ',
    fluxName: 'example-api',
    fluxNamespace: 'apps',
    valuesConfigMap: 'example-values',
    valuesKey: 'production.yaml',
  };
  const several: Partial<TailoringInput> = {
    severalContainers: true,
    containerPaths: [{ name: 'app', valuePath: 'app.resources' }, { name: 'proxy', valuePath: ' nodeSets[name=data-0.a].proxy.resources ' }],
  };
  const containers = [{ name: 'app', valuePath: 'app.resources' }, { name: 'proxy', valuePath: 'nodeSets[name=data-0.a].proxy.resources' }];
  const flux = { name: 'example-api', namespace: 'apps' };
  const valuesConfigMap = { name: 'example-values', key: 'production.yaml' };

  test.each([
    ['raw', {}, {}],
    ['kustomize', {}, {}],
    ['helm', { helmValuePath: 'api.resources' }, { containers }],
    ['flux-helmrelease', { helmValuePath: 'api.resources', flux: { ...flux, valuesConfigMap } }, { containers, flux: { ...flux, valuesConfigMap } }],
    ['flux-kustomization', { flux }, { flux }],
  ] as const)('%s has only the fields of its type, also after the type was changed', (writeBackType, one, many) => {
    expect(spec({ ...everything, writeBackType }).writeBack).toEqual({ ...files, type: writeBackType, ...one });
    expect(spec({ ...everything, ...several, writeBackType }).writeBack).toEqual({ ...files, type: writeBackType, ...many });
  });

  test('leaves out what is optional and empty', () => {
    expect(spec({ writeBackType: 'flux-kustomization' }).writeBack).toEqual({ ...files, type: 'flux-kustomization' });
    expect(spec({ writeBackType: 'flux-helmrelease', helmValuePath: 'resources', valuesConfigMap: 'example-values' }).writeBack).toEqual({
      ...files,
      type: 'flux-helmrelease',
      helmValuePath: 'resources',
      flux: { valuesConfigMap: { name: 'example-values' } },
    });
  });

  test('a GitLab project in subgroups', () => {
    expect(spec({ repository: 'group/subgroup/project' })).toHaveProperty('writeBack.repository', 'group/subgroup/project');
  });

  test('where the autoscaler is, with a path in the values only for Helm', () => {
    const autoscaler = { autoscalerPath: 'apps/hpa.yaml', autoscalerValuePath: 'autoscaling.metrics' };
    expect(spec(autoscaler).writeBack).toMatchObject({ autoscaler: { path: 'apps/hpa.yaml' } });
    expect(spec(autoscaler)).not.toHaveProperty('writeBack.autoscaler.helmValuePath');
    expect(spec({ ...autoscaler, autoscalerPath: '', writeBackType: 'helm', helmValuePath: 'resources' })).toHaveProperty('writeBack.autoscaler', { helmValuePath: 'autoscaling.metrics' });
    expect(tailoringErrors({ ...tailoring, writeBackType: 'helm', helmValuePath: 'resources', autoscalerValuePath: 'autoscaling..metrics' })).toEqual({ autoscalerValuePath: expect.stringContaining('autoscaling.metrics') });
  });

  test.each(['helm', 'flux-helmrelease'] as const)('%s asks for the value paths', (writeBackType) => {
    for (const patch of [{}, { ...several, containerPaths: [] }, { ...several, containerPaths: [{ name: 'app', valuePath: ' ' }] }, { ...several, containerPaths: [...several.containerPaths!, { name: '', valuePath: '' }] }]) {
      expect(tailoringYaml({ ...tailoring, writeBackType, ...patch })).toStartWith('# Please fill in');
    }
  });

  const refused: Array<[string, Partial<TailoringInput>]> = [
    ['helmValuePath', { helmValuePath: 'api..resources' }],
    ['helmValuePath', { helmValuePath: '.resources' }],
    ['helmValuePath', { helmValuePath: 'nodeSets[0].resources' }],
    ['helmValuePath', { helmValuePath: 'nodeSets[name=data]' }],
    ['helmValuePath', { helmValuePath: 'nodeSets[name=data].' }],
    ['containerPaths', { severalContainers: true, containerPaths: [{ name: 'App', valuePath: 'a' }] }],
    ['containerPaths', { severalContainers: true, containerPaths: [{ name: 'app', valuePath: 'a..b' }] }],
    ['containerPaths', { severalContainers: true, containerPaths: [{ name: 'app', valuePath: 'a' }, { name: 'app ', valuePath: 'b' }] }],
    ['containerPaths', { severalContainers: true, containerPaths: [{ name: 'app', valuePath: 'a' }, { name: 'proxy', valuePath: 'a' }] }],
    ['fluxName', { fluxName: 'a b' }],
    ['fluxNamespace', { fluxNamespace: 'Apps' }],
    ['valuesConfigMap', { valuesConfigMap: 'a_b' }],
    ['valuesKey', { valuesConfigMap: 'values', valuesKey: 'a/b' }],
    ['valuesKey', { valuesKey: 'values.yaml' }],
  ];
  test.each(refused)('refuses a wrong %s: %p', (key, patch) => {
    const input: TailoringInput = { ...tailoring, writeBackType: 'flux-helmrelease', helmValuePath: 'resources', ...patch };
    expect(Object.keys(tailoringErrors(input))).toEqual([key]);
    expect(tailoringYaml(input)).toStartWith('# Please correct');
    // The type raw has none of these fields.
    expect(tailoringErrors({ ...input, writeBackType: 'raw' })).toEqual({});
  });

  test('keys of a path without a list are taken as they are', () => {
    expect(tailoringErrors({ ...tailoring, writeBackType: 'helm', helmValuePath: 'my app/v1.resources' })).toEqual({});
  });
});
