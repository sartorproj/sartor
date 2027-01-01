import { useQuery } from '@tanstack/react-query';
import { flatten, settingValue, type Drafts, type SizingField } from '@/lib/sizing';
import { strategiesQuery } from '@/lib/v2/queries';
import { FormField, SelectField, TextField } from '../FormField';
import { Textarea } from '../ui/textarea';

interface Props {
  fields: readonly SizingField[];
  drafts: Drafts;
  onChange: (drafts: Drafts) => void;
  errors: Record<string, string>;
  /** What applies where the form says nothing. */
  preset?: object;
}

/** Settings or guardrails, each of which can be left out. */
export function SizingFields({ fields, drafts, onChange, errors, preset }: Props) {
  const needsStrategies = fields.some((f) => f.kind === 'strategy');
  const { data: strategies } = useQuery({ ...strategiesQuery(), enabled: needsStrategies });
  const fromPreset = flatten(preset ?? {});
  return (
    <div className="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
      {fields.map((f) => {
        const value = drafts[f.path] ?? '';
        const set = (text: string) => onChange({ ...drafts, [f.path]: text });
        const given = f.path in fromPreset ? `Preset: ${settingValue(f.path, fromPreset[f.path])}` : undefined;
        const field = { label: f.unit ? `${f.label} (${f.unit.trim()})` : f.label, hint: f.hint, error: errors[f.path] };
        if (f.kind === 'select' || f.kind === 'strategy') {
          const options = f.options ?? strategies?.items.map((s) => ({ value: s.name, label: s.displayName || s.name })) ?? [];
          return <SelectField key={f.path} {...field} value={value} onChange={set} options={options} none={given ?? 'Not set'} />;
        }
        if (f.kind === 'object') {
          return (
            <FormField key={f.path} {...field}>
              {(props) => <Textarea {...props} value={value} onChange={(e) => set(e.target.value)} placeholder={given ?? f.example} className="min-h-8 font-mono" spellCheck={false} />}
            </FormField>
          );
        }
        return <TextField key={f.path} {...field} value={value} onChange={set} placeholder={given ?? (f.example ? `Not set, such as ${f.example}` : 'Not set')} inputMode={f.kind === 'integer' ? 'numeric' : undefined} />;
      })}
    </div>
  );
}
