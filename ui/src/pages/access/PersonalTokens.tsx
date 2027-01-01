import { useState, type FormEvent } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertTriangle } from 'lucide-react';
import { ApiProblem } from '@/components/ApiProblem';
import { CodeBlock } from '@/components/CopyButton';
import { Section } from '@/components/detail/primitives';
import { errorMessage } from '@/components/detail/usageQueries';
import { SelectField, TextField } from '@/components/FormField';
import { Pill } from '@/components/ops';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { useShownOnce } from '@/components/useShownOnce';
import { apiV2 } from '@/lib/v2/api';
import type { Schemas } from '@/lib/v2/client';
import { personalTokensQuery, sessionQuery } from '@/lib/v2/queries';

type Token = Schemas['PersonalToken'];
type Access = Schemas['PersonalTokenInput']['access'];

const ACCESS = [
  { value: 'read', label: 'read: only reads, whatever your role is' },
  { value: 'write', label: 'write: can do what your role can' },
];

const day = (time: string) => new Date(time).toLocaleDateString();

export function NewToken({ created: { token, personalToken: t }, onDone }: { created: Schemas['NewPersonalToken']; onDone: () => void }) {
  if (useShownOnce()) return null;
  return (
    <Section title={`The token ${t.name}`} description={`It works until ${new Date(t.expiresAt).toLocaleString()}.`}>
      <div className="space-y-3">
        <p role="alert" className="flex items-start gap-2 text-13 text-warn">
          <AlertTriangle aria-hidden className="mt-0.5 h-4 w-4 shrink-0" />
          Copy it now: it is shown only once. Whoever has it can {t.access === 'write' ? 'do what you can' : 'read what you can'}.
        </p>
        <CodeBlock text={token} what="the token" />
        <p className="text-xs text-muted-foreground">
          Send it as <code className="rounded bg-muted px-1 font-mono text-foreground">Authorization: Bearer …</code>
        </p>
        <Button variant="outline" onClick={onDone}>
          I have copied it
        </Button>
      </div>
    </Section>
  );
}

function CreateToken({ onCreated }: { onCreated: (created: Schemas['NewPersonalToken']) => void }) {
  const [name, setName] = useState('');
  const [access, setAccess] = useState<Access>('read');
  const [days, setDays] = useState('30');
  const [checked, setChecked] = useState(false);
  const create = useMutation({
    mutationFn: () => apiV2.createPersonalToken({ name: name.trim(), access, expiresInDays: Number(days) }),
    // The mutation would keep the token in memory.
    gcTime: 0,
    onSuccess: onCreated,
  });
  const errors = {
    name: !name.trim() ? 'Say what it is for' : name.trim().length > 100 ? 'At most 100 characters' : undefined,
    days: /^\d+$/.test(days.trim()) && Number(days) >= 1 && Number(days) <= 90 ? undefined : 'A whole number from 1 to 90',
  };
  const submit = (event: FormEvent) => {
    event.preventDefault();
    setChecked(true);
    if (!errors.name && !errors.days && !create.isPending) create.mutate();
  };
  return (
    <Section title="New token" description="For programs that act for you, such as MCP clients.">
      <form onSubmit={submit} noValidate className="space-y-4">
        <div className="grid grid-cols-1 gap-4 md:grid-cols-3">
          <TextField label="Name" value={name} onChange={setName} error={checked ? errors.name : undefined} placeholder="Editor on my laptop" />
          <SelectField label="Access" value={access} onChange={(v) => setAccess(v as Access)} options={ACCESS} hint={access === 'write' ? 'It can change things in your name.' : undefined} />
          <TextField label="Days it works" value={days} onChange={setDays} error={checked ? errors.days : undefined} inputMode="numeric" hint="At most 90. It also pauses when you haven't signed in for some time." />
        </div>
        {create.error && (
          <p role="alert" className="text-13 text-bad [overflow-wrap:anywhere]">
            Could not create the token: {errorMessage(create.error)}
          </p>
        )}
        <Button type="submit" disabled={create.isPending}>
          {create.isPending ? 'Creating…' : 'Create token'}
        </Button>
      </form>
    </Section>
  );
}

function TokenRow({ token: t }: { token: Token }) {
  const client = useQueryClient();
  const [asking, setAsking] = useState(false);
  const revoke = useMutation({
    mutationFn: () => apiV2.revokePersonalToken(t.id),
    onSettled: () => client.invalidateQueries({ queryKey: personalTokensQuery().queryKey }),
  });
  return (
    <li className="flex flex-wrap items-center gap-x-4 gap-y-2 border-t border-border/60 py-3 text-13 first:border-t-0">
      <div className="min-w-0 flex-1 basis-56">
        <p className="flex flex-wrap items-center gap-2 font-medium [overflow-wrap:anywhere]">
          {t.name} <Pill tone={t.access === 'write' ? 'info' : 'neutral'}>{t.access}</Pill>
        </p>
        <p className="text-xs text-muted-foreground">
          created {day(t.createdAt)} · works until {day(t.expiresAt)} · {t.lastUsedAt ? `last used ${new Date(t.lastUsedAt).toLocaleString()}` : 'not used yet'}
        </p>
        {revoke.error && (
          <p role="alert" className="text-xs text-bad [overflow-wrap:anywhere]">
            Could not revoke it: {errorMessage(revoke.error)}
          </p>
        )}
      </div>
      {asking ? (
        <div className="flex flex-wrap gap-2">
          <Button variant="destructive" size="sm" disabled={revoke.isPending} onClick={() => revoke.mutate()}>
            {revoke.isPending ? 'Revoking…' : 'Revoke for good'}
          </Button>
          <Button variant="ghost" size="sm" onClick={() => setAsking(false)}>
            Cancel
          </Button>
        </div>
      ) : (
        <Button variant="outline" size="sm" aria-label={`Revoke ${t.name}`} onClick={() => setAsking(true)}>
          Revoke
        </Button>
      )}
    </li>
  );
}

function Tokens() {
  const client = useQueryClient();
  const [created, setCreated] = useState<Schemas['NewPersonalToken']>();
  const { data, error, refetch } = useQuery(personalTokensQuery());
  if (!data) return error ? <ApiProblem error={error} what="your tokens" onRetry={refetch} /> : <Panel flush><Loading what="your tokens" /></Panel>;
  return (
    <>
      {created ? (
        <NewToken created={created} onDone={() => setCreated(undefined)} />
      ) : (
        <CreateToken
          onCreated={(c) => {
            setCreated(c);
            client.invalidateQueries({ queryKey: personalTokensQuery().queryKey });
          }}
        />
      )}
      <Section title="Your tokens" description="Signing out doesn't end them.">
        {data.items.length === 0 ? (
          <State kind="empty" title="No tokens yet" />
        ) : (
          <ul aria-label="Your tokens">
            {data.items.map((t) => (
              <TokenRow key={t.id} token={t} />
            ))}
          </ul>
        )}
      </Section>
    </>
  );
}

export default function PersonalTokens() {
  const { data: session } = useQuery(sessionQuery());
  return (
    <Page title="Personal tokens" sentence="For programs that act for you.">
      {session?.caller?.credential === 'session' ? (
        <Tokens />
      ) : (
        <Panel flush>
          <State kind="forbidden" title="Only somebody who signed in has personal tokens">
            {session?.caller?.credential === 'recovery' ? "The recovery key can't create any." : 'An admin creates keys for other programs with "server keys create".'}
          </State>
        </Panel>
      )}
    </Page>
  );
}
