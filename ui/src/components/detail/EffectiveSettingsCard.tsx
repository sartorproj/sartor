import { Link } from 'react-router';
import { Scroller } from '@/components/Scroller';
import { settingLabel, settingValue } from '@/lib/sizing';
import type { Schemas } from '@/lib/v2/client';
import { Section } from './primitives';
import { SettingSource as Source } from './SettingSource';

function Table({ caption, rows, overrode }: { caption: string; rows: Schemas['EffectiveSetting'][]; overrode: string }) {
  if (rows.length === 0) return null;
  return (
    <Scroller>
      <table className="w-full min-w-[34rem] text-left text-13">
        <caption className="px-5 pb-1 pt-3 text-left text-xs font-semibold text-muted-foreground">{caption}</caption>
        <thead className="text-xs text-muted-foreground">
          <tr>
            <th scope="col" className="w-[30%] px-5 py-1.5 font-medium">Setting</th>
            <th scope="col" className="w-[20%] px-2 py-1.5 font-medium">Value</th>
            <th scope="col" className="w-[22%] px-2 py-1.5 font-medium">From</th>
            <th scope="col" className="px-5 py-1.5 font-medium">{overrode}</th>
          </tr>
        </thead>
        <tbody>
          {rows.map((s) => (
            <tr key={s.name} className="border-t border-border/60 align-top">
              <th scope="row" className="px-5 py-1.5 font-normal text-muted-foreground [overflow-wrap:anywhere]">{settingLabel(s.name)}</th>
              <td className="px-2 py-1.5 font-mono [overflow-wrap:anywhere]">{settingValue(s.name, s.value)}</td>
              <td className="px-2 py-1.5"><Source source={s.source} /></td>
              <td className="px-5 py-1.5 text-muted-foreground">
                {s.overrode.length === 0
                  ? 'Nothing'
                  : s.overrode.map((o, i) => (
                      <div key={i} className="[overflow-wrap:anywhere]">
                        <span className="font-mono">{settingValue(s.name, o.value)}</span> from <Source source={o.source} />
                      </div>
                    ))}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </Scroller>
  );
}

/** Each setting of the workload with where it comes from. */
export function EffectiveSettingsCard({ settings }: { settings: Schemas['EffectiveSettings'] }) {
  return (
    <Section
      id="settings"
      title="Settings"
      description="The first that sets something wins: the Tailoring, the override, the policies from the highest priority down, then the Atelier. What none of them sets has a built-in default."
      bodyClassName="p-0 pb-2"
    >
      <div className="px-5 pt-3 text-13 text-muted-foreground">
        {settings.policies.length === 0 ? (
          'No policy applies to this workload.'
        ) : (
          <>
            Policies that apply, the highest priority first:{' '}
            {settings.policies.map((p, i) => (
              <span key={p.name} className="[overflow-wrap:anywhere]">
                {i > 0 && ', '}
                <Link to={`/policies/${encodeURIComponent(p.name)}`} className="text-primary underline underline-offset-2">
                  {p.name}
                </Link>{' '}
                <span className="text-muted-foreground">({p.priority})</span>
              </span>
            ))}
          </>
        )}
      </div>
      <Table caption="Guardrails" rows={settings.guardrails} overrode="Not used" />
      <Table caption="Settings" rows={settings.settings} overrode="Instead of" />
    </Section>
  );
}
