import { useId, type ReactNode } from 'react';
import { Input } from './ui/input';
import { Label } from './ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from './ui/select';

interface FieldProps {
  label: string;
  hint?: ReactNode;
  error?: string;
  children: (props: { id: string; 'aria-invalid'?: true; 'aria-describedby'?: string }) => ReactNode;
}

/** A label, a control and what helps or is wrong with it. */
export function FormField({ label, hint, error, children }: FieldProps) {
  const id = useId();
  const note = error ?? hint;
  return (
    <div className="min-w-0 space-y-1.5">
      <Label htmlFor={id} className="text-13">
        {label}
      </Label>
      {children({ id, 'aria-invalid': error ? true : undefined, 'aria-describedby': note ? `${id}-note` : undefined })}
      {note && (
        <p id={`${id}-note`} className={error ? 'text-xs text-bad [overflow-wrap:anywhere]' : 'text-xs text-muted-foreground'}>
          {note}
        </p>
      )}
    </div>
  );
}

export function TextField({ value, onChange, placeholder, inputMode, disabled, ...field }: Omit<FieldProps, 'children'> & { value: string; onChange: (value: string) => void; placeholder?: string; inputMode?: 'numeric'; disabled?: boolean }) {
  return (
    <FormField {...field}>
      {(props) => <Input {...props} value={value} onChange={(e) => onChange(e.target.value)} placeholder={placeholder} inputMode={inputMode} disabled={disabled} autoComplete="off" spellCheck={false} />}
    </FormField>
  );
}

/** Radix Select reserves the empty string. */
const NONE = '\u0000none';

export interface Option {
  value: string;
  label: string;
}

export function SelectField({ value, onChange, options, none, ...field }: Omit<FieldProps, 'children'> & { value: string; onChange: (value: string) => void; options: readonly Option[]; /** The label of the empty value; without it a value has to be picked. */ none?: string }) {
  const known = value === '' || options.some((o) => o.value === value);
  return (
    <FormField {...field}>
      {(props) => (
        <Select value={value || NONE} onValueChange={(v) => onChange(v === NONE ? '' : v)}>
          <SelectTrigger {...props} className="[&>span]:truncate">
            <SelectValue />
          </SelectTrigger>
          <SelectContent className="max-w-[min(40rem,90vw)]">
            {none !== undefined && <SelectItem value={NONE}>{none}</SelectItem>}
            {[...options, ...(known ? [] : [{ value, label: value }])].map((o) => (
              <SelectItem key={o.value} value={o.value} className="[overflow-wrap:anywhere]">
                {o.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      )}
    </FormField>
  );
}
