import { sourceText } from '@/lib/effective';
import { settingLabel, settingValue } from '@/lib/sizing';
import type { Schemas } from '@/lib/v2/client';

function Side({ name, value }: { name: string; value: Schemas['SettingValue'] | undefined }) {
  return (
    <span className="[overflow-wrap:anywhere]" title={value && sourceText(value.source)}>
      {value ? settingValue(name, value.value) : 'not set'}
    </span>
  );
}

/** What a workload would get instead of what it has. */
export function SettingChanges({ changes }: { changes: Schemas['SettingChange'][] }) {
  return (
    <ul className="mt-1 space-y-0.5 text-muted-foreground">
      {changes.map((c) => (
        <li key={c.name}>
          {settingLabel(c.name)}: <Side name={c.name} value={c.before} />
          <span aria-hidden> → </span>
          <span className="sr-only"> to </span>
          <span className="text-foreground">
            <Side name={c.name} value={c.after} />
          </span>
        </li>
      ))}
    </ul>
  );
}
