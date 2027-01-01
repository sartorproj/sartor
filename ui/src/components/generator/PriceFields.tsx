import { Plus, X } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { MAX_GPU_PRICES, type AtelierErrors, type AtelierInput, type GPUPriceInput } from '@/lib/atelierYaml';
import { GPU_MODELS } from '@/lib/gpuModels';

type PriceInput = Pick<AtelierInput, 'priceProvider' | 'priceRegion' | 'cpuPrice' | 'memoryPrice' | 'gpuPrices'>;

/** Radix Select reserves the empty string for "no value". */
const NONE = 'none';
const PROVIDERS = [
  { value: 'aws', label: 'AWS', region: 'us-east-1' },
  { value: 'azure', label: 'Azure', region: 'eastus' },
  { value: 'gcp', label: 'Google Cloud', region: 'us-central1' },
] as const;

const row = 'grid grid-cols-1 gap-4 md:grid-cols-2';

/** The prices savings are shown with: list prices of a cloud provider, your own, or both. */
export function PriceFields({ value, onChange, errors }: { value: PriceInput; onChange: (patch: Partial<PriceInput>) => void; errors: AtelierErrors }) {
  const provider = PROVIDERS.find((p) => p.value === value.priceProvider);
  const setGPU = (index: number, patch: Partial<GPUPriceInput>) => onChange({ gpuPrices: value.gpuPrices.map((p, i) => (i === index ? { ...p, ...patch } : p)) });

  const field = (key: 'priceRegion' | 'cpuPrice' | 'memoryPrice', label: string, placeholder: string, hint: string) => (
    <div className="space-y-2">
      <Label htmlFor={`a-${key}`}>{label}</Label>
      <Input
        id={`a-${key}`}
        value={value[key]}
        onChange={(e) => onChange({ [key]: e.target.value })}
        placeholder={placeholder}
        aria-invalid={errors[key] ? true : undefined}
        aria-describedby={`a-${key}-note`}
      />
      <p id={`a-${key}-note`} className={errors[key] ? 'text-xs text-bad' : 'text-xs text-muted-foreground'}>
        {errors[key] ?? hint}
      </p>
    </div>
  );

  return (
    <div className="space-y-4 border-t border-border pt-4">
      <div className={row}>
        <div className="space-y-2">
          <Label htmlFor="a-priceProvider">Prices</Label>
          <Select value={value.priceProvider || NONE} onValueChange={(v) => onChange({ priceProvider: v === NONE ? '' : (v as PriceInput['priceProvider']) })}>
            <SelectTrigger id="a-priceProvider">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={NONE}>No list prices</SelectItem>
              {PROVIDERS.map((p) => (
                <SelectItem key={p.value} value={p.value}>
                  {p.label} list prices
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <p className="text-xs text-muted-foreground">Without any price, savings are only shown as CPU, memory and GPU hours</p>
        </div>
        {provider && field('priceRegion', 'Region', provider.region, `${provider.region} when empty`)}
      </div>
      <div className={row}>
        {field('cpuPrice', 'Your Price per CPU Core and Hour', '0.03', 'Replaces the list price')}
        {field('memoryPrice', 'Your Price per GiB of Memory and Hour', '0.004', 'Replaces the list price')}
      </div>
      <fieldset className="space-y-2" aria-describedby="a-gpus-note">
        <legend className="mb-2 text-sm font-medium leading-none">Your Prices per GPU and Hour</legend>
        {value.gpuPrices.map((gpu, i) => (
          <div key={i} className="flex items-center gap-2">
            <Input aria-label={`Model of GPU ${i + 1}`} list="a-gpu-models" value={gpu.model} onChange={(e) => setGPU(i, { model: e.target.value })} placeholder="a100-80gb" />
            <Input aria-label={`Price of GPU ${i + 1}`} inputMode="decimal" value={gpu.perHour} onChange={(e) => setGPU(i, { perHour: e.target.value })} placeholder="1.80" className="w-2/5" />
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="shrink-0"
              aria-label={`Remove GPU ${i + 1}`}
              onClick={() => onChange({ gpuPrices: value.gpuPrices.filter((_, j) => j !== i) })}
            >
              <X className="h-3.5 w-3.5" />
            </Button>
          </div>
        ))}
        <datalist id="a-gpu-models">
          {GPU_MODELS.map((m) => (
            <option key={m.key} value={m.key}>
              {m.name}
            </option>
          ))}
        </datalist>
        <p id="a-gpus-note" className={errors.gpuPrices ? 'text-xs text-bad' : 'text-xs text-muted-foreground'}>
          {errors.gpuPrices ??
            'Replaces the list price of nodes with this model. Such a node costs its GPUs plus its CPU and memory, so list prices or both prices above are needed too. For a model that is not in the list, use its name in the DCGM exporter in lower case, with dashes and without nvidia. Needs a Sartor version with GPU savings.'}
        </p>
        <Button type="button" variant="outline" size="sm" disabled={value.gpuPrices.length >= MAX_GPU_PRICES} onClick={() => onChange({ gpuPrices: [...value.gpuPrices, { model: '', perHour: '' }] })}>
          <Plus className="mr-1.5 h-3.5 w-3.5" /> Add GPU
        </Button>
      </fieldset>
    </div>
  );
}
