import { Link } from 'react-router';
import { CodeBlock } from '@/components/CopyButton';
import { ExternalLink } from '@/components/ExternalLink';
import { Pill } from '@/components/ops';
import { Panel } from '@/components/Page';
import { envFile, isMissing, needText, secretCommand, type Integration } from '@/lib/integrations';
import type { Schemas } from '@/lib/v2/client';

function SettingRow({ setting: s, all }: { setting: Schemas['IntegrationSetting']; all: Schemas['IntegrationSetting'][] }) {
  const missing = isMissing(s, all);
  return (
    <li className="flex flex-wrap items-start justify-between gap-x-4 gap-y-1 border-t border-border px-4 py-2.5">
      <div className="min-w-0 max-w-[60ch] [overflow-wrap:anywhere]">
        <code className="font-mono text-13 font-medium">{s.name}</code>
        <p className="text-13 text-muted-foreground">
          {[needText(s, all), s.secret && 'Secret.', s.default !== undefined && `Default: ${s.default}.`, s.help].filter(Boolean).join(' ')}
        </p>
      </div>
      <Pill tone={s.set ? 'good' : missing ? 'warn' : 'neutral'}>{s.set ? 'Set' : missing ? 'Missing' : 'Not set'}</Pill>
    </li>
  );
}

/** How an administrator connects it. It names what to set and never asks for a value. */
export function SetupGuide({ integration: i }: { integration: Integration }) {
  const environment = i.configuredBy === 'environment' && i.settings.length > 0;
  const complete = !i.settings.some((s) => isMissing(s, i.settings));
  // Without alternatives, webhooks are the only way.
  const choice = i.settings.some((s) => s.alternative);
  return (
    <>
      {i.settings.length > 0 && (
        <Panel title="Settings" note="Values are never shown" flush>
          <ul>
            {i.settings.map((s) => (
              <SettingRow key={s.name} setting={s} all={i.settings} />
            ))}
          </ul>
        </Panel>
      )}
      <Panel title={complete && environment ? 'How to change them' : 'How to set it up'}>
        <div className="grid grid-cols-[minmax(0,1fr)] gap-3">
          {i.configuredBy === 'atelier' ? (
            <p>
              These are fields of the Atelier. <Link to="/settings" className="font-medium text-primary hover:underline">Open the settings</Link>
            </p>
          ) : i.configuredBy === 'agent' ? (
            <p>Nothing to set on the server: the agent of each cluster looks for it. The list of clusters says what it found.</p>
          ) : environment ? (
            <ol className="grid grid-cols-[minmax(0,1fr)] gap-4 [&>li]:grid [&>li]:grid-cols-[minmax(0,1fr)] [&>li]:gap-2">
              <li>
                <p>1. Write the values into a file <code className="font-mono text-13">sartor-{i.id}.env</code>. This page never asks for them.{choice && ' Leave out what you don’t use.'}</p>
                <CodeBlock text={envFile(i.settings)} what="the file with the settings" />
              </li>
              <li>
                <p>2. Make a Secret of it, then delete the file. The namespace is the one of your server.</p>
                <CodeBlock text={secretCommand(i.id)} what="the command for the Secret" />
              </li>
              <li>
                <p>3. Give the Secret to the environment of the server, for example with <code className="font-mono text-13">envFrom</code>, and restart it.</p>
              </li>
              {i.kinds.includes('alerts') && (
                <li>
                  <p>{choice ? `4. Only if you use webhooks: let ${i.name} send them to this address of your server.` : `4. Let ${i.name} send its alerts to this address of your server.`}</p>
                  <CodeBlock text={`/api/v2/alert-receivers/${i.id}`} what="the address for alerts" />
                </li>
              )}
            </ol>
          ) : (
            <p>The documentation says how.</p>
          )}
          {!!i.rights?.length && (
            <div>
              <p className="font-medium">What its credential has to be allowed, and no more</p>
              <ul className="mt-1 list-disc pl-5">
                {i.rights.map((right) => (
                  <li key={right} className="[overflow-wrap:anywhere]">{right}</li>
                ))}
              </ul>
            </div>
          )}
          <p><ExternalLink href={i.docsURL}>Documentation of {i.name}</ExternalLink></p>
        </div>
      </Panel>
    </>
  );
}
