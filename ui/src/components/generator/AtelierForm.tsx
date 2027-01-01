import type { ReactNode } from 'react';
import { Panel } from '@/components/Page';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { atelierErrors, type AtelierInput } from '@/lib/atelierYaml';
import { PRESET_LABELS } from '@/lib/metricsSource';
import { PriceFields } from './PriceFields';

type TextKey = { [K in keyof AtelierInput]: AtelierInput[K] extends string ? K : never }[keyof AtelierInput];

const PRESET_HINTS: Record<AtelierInput['preset'], string> = {
  otel: 'From the kubeletstats and k8s_cluster receivers',
  'prometheus-names': 'From cAdvisor and kube-state-metrics, scraped by the prometheus receiver',
  signoz: 'The metrics tables of SigNoz. Needs a Sartor version with this preset.',
};

export function AtelierForm({ value, onChange }: { value: AtelierInput; onChange: (value: AtelierInput) => void }) {
  const errors = atelierErrors(value);
  const set = (patch: Partial<AtelierInput>) => onChange({ ...value, ...patch });

  const field = (key: TextKey, label: string, placeholder: string, hint?: ReactNode) => {
    const id = `a-${key}`;
    const note = errors[key] ?? hint;
    return (
      <div className="space-y-2">
        <Label htmlFor={id}>{label}</Label>
        <Input
          id={id}
          value={value[key]}
          onChange={(e) => set({ [key]: e.target.value })}
          placeholder={placeholder}
          aria-invalid={errors[key] ? true : undefined}
          aria-describedby={note ? `${id}-note` : undefined}
        />
        {note && (
          <p id={`${id}-note`} className={errors[key] ? 'text-xs text-bad' : 'text-xs text-muted-foreground'}>
            {note}
          </p>
        )}
      </div>
    );
  };

  const select = <K extends TextKey>(key: K, label: string, options: Array<{ value: AtelierInput[K]; label: string }>, hint?: string) => (
    <div className="space-y-2">
      <Label htmlFor={`a-${key}`}>{label}</Label>
      <Select value={value[key]} onValueChange={(v) => set({ [key]: v })}>
        <SelectTrigger id={`a-${key}`}>
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {options.map((o) => (
            <SelectItem key={o.value} value={o.value}>
              {o.label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {hint && <p className="text-xs text-muted-foreground">{hint}</p>}
    </div>
  );

  const gitlab = value.gitProvider === 'gitlab';
  const row = 'grid grid-cols-1 gap-4 md:grid-cols-2';
  return (
    <Panel title="Atelier" note="Where the metrics are, and how Sartor opens pull requests">
      <div className="space-y-4">
        <div className={row}>
          {field('name', 'Name *', 'default', 'Cluster-wide; Sartor uses one Atelier')}
          {select('source', 'Metrics Source *', [{ value: 'prometheus', label: 'Prometheus' }, { value: 'clickhouse', label: 'ClickHouse' }], value.source === 'clickhouse' ? 'Needs a Sartor version with ClickHouse support' : undefined)}
        </div>

        {value.source === 'prometheus' ? (
          <>
            {field('prometheusUrl', 'Prometheus URL *', 'http://prometheus.monitoring.svc:9090')}
            <div className={row}>
              {field('prometheusSecret', 'Credentials Secret', 'prometheus-auth', 'Keys username and password, or token')}
              {field('prometheusSecretNamespace', 'Secret Namespace', 'sartor-system')}
            </div>
            {field('clusterLabel', 'Cluster Label', 'cluster', 'Only when one Prometheus holds several clusters')}
          </>
        ) : (
          <>
            {field('clickhouseUrl', 'ClickHouse URL *', 'http://clickhouse.observability.svc:8123', 'The HTTP interface, without credentials')}
            <div className={row}>
              {field('clickhouseSecret', 'Credentials Secret', 'clickhouse-auth', 'Keys username and password, in the namespace Sartor runs in. Use a user that can only read the metrics tables.')}
              {field('database', 'Database', value.preset === 'signoz' ? 'signoz_metrics' : 'default')}
            </div>
            <div className={row}>
              {select(
                'preset',
                'Preset',
                (['otel', 'prometheus-names', 'signoz'] as const).map((preset) => ({ value: preset, label: PRESET_LABELS[preset] })),
                PRESET_HINTS[value.preset],
              )}
              {field('clusterAttribute', 'Cluster Attribute', 'k8s.cluster.name', 'Only when the tables hold several clusters')}
            </div>
            <div className={row}>
              {value.preset === 'signoz' ? (
                <>
                  {field('samplesTable', 'Samples Table', 'distributed_samples_v4')}
                  {field('timeSeriesTable', 'Time Series Table', 'distributed_time_series_v4')}
                </>
              ) : (
                <>
                  {field('gaugeTable', 'Gauge Table', 'otel_metrics_gauge')}
                  {field('sumTable', 'Sum Table', 'otel_metrics_sum')}
                </>
              )}
            </div>
            {field('maxExecutionTime', 'Query Time Limit', '30s')}
          </>
        )}

        <div className="flex items-center space-x-2">
          <input type="checkbox" id="a-skip-verify" checked={value.skipVerify} onChange={(e) => set({ skipVerify: e.target.checked })} className="h-4 w-4 rounded border-input accent-primary" />
          <Label htmlFor="a-skip-verify" className="cursor-pointer">
            Skip TLS certificate verification
          </Label>
        </div>

        <div className={`${row} border-t border-border pt-4`}>
          {select(
            'gitProvider',
            'Git Provider *',
            [{ value: 'github', label: 'GitHub' }, { value: 'gitlab', label: 'GitLab' }],
            gitlab ? 'Needs a Sartor version with GitLab support' : undefined,
          )}
          {gitlab
            ? field('gitSecret', 'Git Secret *', 'gitlab-token', 'Key token with the scope api, and ca.crt when GitLab uses a private CA')
            : field('gitSecret', 'Git Secret *', 'github-token', 'Key token, or the keys of a GitHub App')}
        </div>
        <div className={row}>
          {field('gitSecretNamespace', 'Git Secret Namespace', 'sartor-system', 'The namespace Sartor runs in')}
          {gitlab && field('gitBaseUrl', 'GitLab URL', 'https://gitlab.example.com', 'Only for a self-managed GitLab')}
        </div>

        <div className="space-y-2 border-t border-border pt-4">
          <div className="flex items-center space-x-2">
            <input type="checkbox" id="a-flux" aria-describedby="a-flux-note" checked={value.fluxRead} onChange={(e) => set({ fluxRead: e.target.checked })} className="h-4 w-4 rounded border-input accent-primary" />
            <Label htmlFor="a-flux" className="cursor-pointer">
              Read the resources of Flux
            </Label>
          </div>
          <p id="a-flux-note" className="text-xs text-muted-foreground">
            Sartor then warns when a HelmRelease or Kustomization is suspended, not ready or overrides the values. Needs a Sartor version with Flux
            support, and the permission to get both kinds.
          </p>
        </div>

        <PriceFields value={value} onChange={set} errors={errors} />
      </div>
    </Panel>
  );
}
