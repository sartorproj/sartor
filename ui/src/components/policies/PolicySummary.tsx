import { Link } from 'react-router';
import { policyPath } from '@/lib/paths';
import { modeText, placeOf, scopeText, type Policy, type PolicyInput } from '@/lib/policies';
import { flatten, settingLabel, settingValue } from '@/lib/sizing';
import { Panel } from '../Page';
import { SettingRow } from '../SettingRow';

function Names({ policies }: { policies: Policy[] }) {
  return (
    <ul>
      {policies.map((p) => (
        <li key={p.name}>
          <Link to={policyPath(p.name)} target="_blank" className="text-primary hover:underline">
            {p.name}
          </Link>{' '}
          ({p.priority})
        </li>
      ))}
    </ul>
  );
}

const SHOWN = 3;

/** What the form says so far, in words, and where the policy stands among the others. */
export function PolicySummary({ name, input, others }: { name: string; input: PolicyInput; others: Policy[] }) {
  const { above, below } = placeOf(input, others);
  const limits = Object.entries(flatten(input.guardrails ?? {}));
  return (
    <aside aria-label="Summary" className="grid gap-4 xl:sticky xl:top-4">
      <Panel title={name || 'The new policy'} flush>
        <ul>
          <SettingRow name="For">{scopeText(input.scope ?? {})}</SettingRow>
          <SettingRow name="Changes">{modeText(input.mode)}</SettingRow>
          <SettingRow name="Limits">{limits.length > 0 ? limits.map(([key, value]) => `${settingLabel(key)}: ${settingValue(key, value)}`).join(', ') : input.preset ? `From the preset ${input.preset}` : 'None of its own'}</SettingRow>
          {!input.enabled && <SettingRow name="State">Off, so it changes nothing</SettingRow>}
        </ul>
      </Panel>
      <Panel title="Its place" flush>
        {!input.priority ? (
          <p className="px-4 pb-4 text-muted-foreground">Give it a priority to see which policies win over it.</p>
        ) : above.length + below.length === 0 ? (
          <p className="px-4 pb-4 text-muted-foreground">No other policy can match the same workloads.</p>
        ) : (
          <ul>
            {above.length > 0 && (
              <SettingRow name="Loses to">
                <Names policies={above.slice(-SHOWN)} />
                {above.length > SHOWN && `and ${above.length - SHOWN} more`}
              </SettingRow>
            )}
            {below.length > 0 && (
              <SettingRow name="Wins over">
                <Names policies={below.slice(0, SHOWN)} />
                {below.length > SHOWN && `and ${below.length - SHOWN} more`}
              </SettingRow>
            )}
          </ul>
        )}
      </Panel>
    </aside>
  );
}
