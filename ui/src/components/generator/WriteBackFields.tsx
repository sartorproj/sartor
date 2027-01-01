import { Plus, X } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { hasHelmValues, isFluxType, MAX_CONTAINER_PATHS, WRITE_BACK_TYPES, type WriteBackErrors, type WriteBackInput, type WriteBackType } from '@/lib/generatorYaml';

type TextKey = 'repository' | 'filePath' | 'helmValuePath' | 'fluxName' | 'fluxNamespace' | 'valuesConfigMap' | 'valuesKey' | 'autoscalerPath' | 'autoscalerValuePath';

const FLUX_VERSION = 'Needs a Sartor version with Flux write-back.';

const TYPES: Record<WriteBackType, { hint: string; file: string }> = {
  raw: { hint: 'The manifest of the workload', file: 'manifests/app.yaml' },
  helm: { hint: 'A values file of a Helm chart', file: 'charts/app/values.yaml' },
  kustomize: { hint: 'A patch of a kustomize overlay', file: 'overlays/production/resources.yaml' },
  'flux-helmrelease': { hint: `The file with the HelmRelease. ${FLUX_VERSION}`, file: 'apps/app/helmrelease.yaml' },
  'flux-kustomization': { hint: `The file with the Flux Kustomization, whose spec.patches are changed. ${FLUX_VERSION}`, file: 'clusters/production/apps.yaml' },
};

const row = 'grid grid-cols-1 gap-4 md:grid-cols-2';

/** Where a Tailoring writes its recommendations: the repository, the file and the place in it. */
export function WriteBackFields({ value, onChange, errors }: { value: WriteBackInput; onChange: (value: WriteBackInput) => void; errors: WriteBackErrors }) {
  const type = value.writeBackType;
  const set = (patch: Partial<WriteBackInput>) => onChange({ ...value, ...patch });
  const setContainer = (index: number, patch: Partial<WriteBackInput['containerPaths'][number]>) =>
    set({ containerPaths: value.containerPaths.map((c, i) => (i === index ? { ...c, ...patch } : c)) });

  const field = (key: TextKey, label: string, placeholder: string, hint?: string) => {
    const id = `t-${key}`;
    const error = key in errors ? errors[key as keyof WriteBackErrors] : undefined;
    const note = error ?? hint;
    return (
      <div className="space-y-2">
        <Label htmlFor={id}>{label}</Label>
        <Input
          id={id}
          value={value[key]}
          onChange={(e) => set({ [key]: e.target.value })}
          placeholder={placeholder}
          aria-invalid={error ? true : undefined}
          aria-describedby={note ? `${id}-note` : undefined}
        />
        {note && (
          <p id={`${id}-note`} className={error ? 'text-xs text-bad' : 'text-xs text-muted-foreground'}>
            {note}
          </p>
        )}
      </div>
    );
  };

  const pathStart =
    type === 'helm' ? 'From the top of the values file.' : value.valuesConfigMap.trim() ? 'From the top of the values in the ConfigMap.' : 'Starts below spec.values.';
  const listHint = 'nodeSets[name=data].resources selects an item of a list.';

  return (
    <>
      <div className={row}>
        {field('repository', 'Repository *', 'org/repo', 'Or a URL on the Git host of the Atelier. A GitLab project can be in subgroups: group/subgroup/project.')}
        {field('filePath', 'File Path *', TYPES[type].file)}
      </div>

      <div className={row}>
        <div className="space-y-2">
          <Label htmlFor="t-writeback-type">Write-back Type *</Label>
          <Select value={type} onValueChange={(v) => set({ writeBackType: v as WriteBackType })}>
            <SelectTrigger id="t-writeback-type">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {WRITE_BACK_TYPES.map((t) => (
                <SelectItem key={t} value={t}>
                  {t}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <p className="text-xs text-muted-foreground">{TYPES[type].hint}</p>
        </div>
        {hasHelmValues(type) && (
          <div className="space-y-2">
            <Label htmlFor="t-value-paths">Containers *</Label>
            <Select value={value.severalContainers ? 'several' : 'one'} onValueChange={(v) => set({ severalContainers: v === 'several' })}>
              <SelectTrigger id="t-value-paths">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="one">One</SelectItem>
                <SelectItem value="several">Several, each with its own path</SelectItem>
              </SelectContent>
            </Select>
            {value.severalContainers && type === 'helm' && <p className="text-xs text-muted-foreground">Needs a Sartor version with paths per container</p>}
          </div>
        )}
      </div>

      {isFluxType(type) && (
        <div className={row}>
          {field('fluxName', type === 'flux-helmrelease' ? 'HelmRelease Name' : 'Kustomization Name', 'app', 'Only when the file has several')}
          {field('fluxNamespace', type === 'flux-helmrelease' ? 'HelmRelease Namespace' : 'Kustomization Namespace', 'flux-system', 'Only when several have the same name')}
        </div>
      )}
      {type === 'flux-helmrelease' && (
        <div className={row}>
          {field('valuesConfigMap', 'Values ConfigMap', 'app-values', 'Only when the values are in a ConfigMap in the same file, which the HelmRelease reads with valuesFrom')}
          {field('valuesKey', 'Values Key', 'values.yaml', 'The key in the ConfigMap')}
        </div>
      )}

      {hasHelmValues(type) && !value.severalContainers && field('helmValuePath', 'Value Path *', 'deployment.resources', `The resources in the values. ${pathStart} ${listHint}`)}
      {hasHelmValues(type) && value.severalContainers && (
        <fieldset className="space-y-2" aria-describedby="t-containers-note">
          <legend className="mb-2 text-sm font-medium leading-none">Value Path of Each Container *</legend>
          {value.containerPaths.map((c, i) => (
            <div key={i} className="flex items-center gap-2">
              <Input aria-label={`Name of container ${i + 1}`} value={c.name} onChange={(e) => setContainer(i, { name: e.target.value })} placeholder="app" className="w-2/5" />
              <Input aria-label={`Value path of container ${i + 1}`} value={c.valuePath} onChange={(e) => setContainer(i, { valuePath: e.target.value })} placeholder="app.resources" />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="shrink-0"
                aria-label={`Remove container ${i + 1}`}
                disabled={value.containerPaths.length === 1}
                onClick={() => set({ containerPaths: value.containerPaths.filter((_, j) => j !== i) })}
              >
                <X className="h-3.5 w-3.5" />
              </Button>
            </div>
          ))}
          <p id="t-containers-note" className={errors.containerPaths ? 'text-xs text-bad' : 'text-xs text-muted-foreground'}>
            {errors.containerPaths ?? `The resources of each container in the values. ${pathStart} ${listHint}`}
          </p>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={value.containerPaths.length >= MAX_CONTAINER_PATHS}
            onClick={() => set({ containerPaths: [...value.containerPaths, { name: '', valuePath: '' }] })}
          >
            <Plus className="mr-1.5 h-3.5 w-3.5" />
            Add container
          </Button>
        </fieldset>
      )}

      <div className={row}>
        {field('autoscalerPath', 'File of the Autoscaler', 'manifests/hpa.yaml', 'To convert percentage targets, when the HPA or ScaledObject isn’t in the file above')}
        {hasHelmValues(type) &&
          field('autoscalerValuePath', 'Value Path of the Autoscaler', 'autoscaling.metrics', 'The list of metrics or triggers in the values. Converting targets in Helm values needs it. Leave it empty when the file is a manifest.')}
      </div>
    </>
  );
}
