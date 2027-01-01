import { useId, useState } from 'react';
import { useInfiniteQuery, useQuery } from '@tanstack/react-query';
import { placeText } from '@/lib/access';
import { isReplaced, personLabels, subjectText, type ApiKey } from '@/lib/accessRules';
import { providerName } from '@/lib/session';
import { useServer } from '@/lib/server';
import { useSettled } from '@/lib/useSettled';
import { isUnavailable, type Schemas } from '@/lib/v2/client';
import { apiKeysQuery, groupsQuery, usersQuery } from '@/lib/v2/queries';
import { errorMessage } from '../detail/usageQueries';
import { FormField, SelectField, TextField } from '../FormField';
import { Input } from '../ui/input';

type Subject = Schemas['AccessSubject'];
type OnChange = (value: Subject, name?: string) => void;

const day = (time: string) => new Date(time).toLocaleDateString();

/** Several keys can have the same name, so what tells them apart is there too. */
const keyLabel = (key: ApiKey) => `${key.name} (${key.id})${key.state === 'active' ? '' : `, ${key.state}`}`;

function keyHint(key: ApiKey | undefined): string {
  if (!key) return 'A key also keeps the role that it was created with.';
  const own = `The key ${key.id} has the role ${key.role} in ${placeText(key)} by itself. A rule can only add to that.`;
  if (key.state === 'active') return `${own} It expires on ${day(key.expiresAt)}.`;
  return `This key ${key.state === 'revoked' ? 'was revoked' : 'has expired'}, so the rule has no effect.`;
}

function KeyField({ value, onChange, error }: { value: Subject; onChange: OnChange; error?: string }) {
  const { data, error: failed, isPending } = useQuery(apiKeysQuery());
  const set = (id: string) => onChange({ type: 'apiKey', id });

  if (failed && !data) {
    return (
      <TextField
        label="Id of the API key"
        value={value.id}
        onChange={set}
        error={error}
        hint={`${isUnavailable(failed) ? "This server can't list its keys." : `Could not load the keys: ${errorMessage(failed)}.`} "server keys list" shows their ids.`}
      />
    );
  }
  const keys = data?.items ?? [];
  const chosen = keys.find((k) => k.id === value.id);
  const offered = keys.filter((k) => k.state === 'active' || k === chosen);
  return (
    <SelectField
      label="API key"
      value={value.id}
      onChange={set}
      options={offered.map((k) => ({ value: k.id, label: keyLabel(k) }))}
      none={isPending ? 'Loading the keys…' : offered.length > 0 ? 'Choose a key' : 'There are no active keys'}
      error={error}
      hint={!isPending && value.id && !chosen ? "This key isn't there any more, so the rule has no effect." : keyHint(chosen)}
    />
  );
}

function PersonField({ value, name, providers, onChange, error }: { value: Subject; name?: string; providers: Schemas['IdentityProvider'][]; onChange: OnChange; error?: string }) {
  const [search, setSearch] = useState('');
  const { data, error: failed, isPending } = useInfiniteQuery(usersQuery(useSettled(search.trim())));
  const people = data?.pages[0].items ?? [];
  const sent = providers.length > 0 && providers.every((p) => p.scim);
  const labels = personLabels(people, providers);
  const chosen = people.find((u) => u.id === value.id);
  const options = people.map((u, i) => ({ value: u.id, label: labels[i] }));
  if (value.id && !chosen) options.unshift({ value: value.id, label: name ? `${name}, ${value.id}` : value.id });
  return (
    <div className="space-y-3">
      <TextField label="Find a person" value={search} onChange={setSearch} placeholder="Name, user name or email" />
      <SelectField
        label="Person"
        value={value.id}
        onChange={(id) => onChange({ type: 'person', id }, people.find((u) => u.id === id)?.name ?? (id === value.id ? name : undefined))}
        options={options}
        none={isPending ? 'Loading the people…' : people.length > 0 ? 'Choose a person' : search.trim() ? 'Nobody matches' : sent ? 'The identity provider has sent nobody yet' : 'Nobody has signed in yet'}
        error={error}
        hint={failed && !data ? `Could not load the people: ${errorMessage(failed)}` : data?.pages[0].nextPageToken ? 'Not everybody is in this list. Search to find others.' : chosen?.active === false ? 'The identity provider has disabled this person, so the rule has no effect for now.' : sent ? 'Everybody whom the identity provider has sent is here.' : 'Only people who have signed in once are here. For others, use a group.'}
      />
    </div>
  );
}

/** Two groups can have the same name, so what tells them apart is there too. */
function ScimGroupField({ value, name, providers, onChange, error }: { value: Subject; name?: string; providers: Schemas['IdentityProvider'][]; onChange: OnChange; error?: string }) {
  const [search, setSearch] = useState('');
  const { data, error: failed, isPending } = useInfiniteQuery(groupsQuery(useSettled(search.trim())));
  const groups = data?.pages[0].items ?? [];
  const chosen = groups.find((g) => g.id === value.id);
  const several = providers.filter((p) => p.scim).length > 1;
  const options = groups.map((g) => ({
    value: g.id,
    label: [g.name, several && providerName(providers, g.provider), groups.some((o) => o !== g && o.name === g.name) && (g.externalId ?? g.id)].filter(Boolean).join(', '),
  }));
  if (value.id && !chosen) options.unshift({ value: value.id, label: name ?? value.id });
  const choose = (id: string) => {
    const group = groups.find((g) => g.id === id);
    if (group) onChange({ type: 'scimGroup', id, provider: group.provider }, group.name);
  };
  return (
    <div className="space-y-3">
      <TextField label="Find a group" value={search} onChange={setSearch} placeholder="Name, or its id at the identity provider" />
      <SelectField
        label="Group"
        value={value.id}
        onChange={choose}
        options={options}
        none={isPending ? 'Loading the groups…' : groups.length > 0 ? 'Choose a group' : search.trim() ? 'No group matches' : 'The identity provider has sent no groups yet'}
        error={error}
        hint={
          failed && !data
            ? `Could not load the groups: ${errorMessage(failed)}`
            : chosen
              ? `${chosen.members === 1 ? 'One active person is' : `${chosen.members} active people are`} in it.${chosen.adminGroup ? ' The settings of the server already give it the role admin.' : ''}`
              : data?.pages[0].nextPageToken
                ? 'Not all groups are in this list. Search to find others.'
                : undefined
        }
      />
    </div>
  );
}

function GroupField({ value, providers, own, onChange, error }: { value: Subject; providers: Schemas['IdentityProvider'][]; /** The groups of the caller, to choose from. */ own: { provider?: string; groups: string[] }; onChange: OnChange; error?: string }) {
  const list = useId();
  return (
    <div className="space-y-3">
      <SelectField
        label="Identity provider"
        value={value.provider ?? ''}
        onChange={(provider) => onChange({ ...value, provider: provider || undefined })}
        options={providers.map((p) => ({ value: p.id, label: p.name }))}
        none={value.provider ? undefined : 'Choose where the group is from'}
        error={value.id.trim() && !value.provider ? error : undefined}
      />
      <FormField label="Group" error={!value.id.trim() || value.provider ? error : undefined} hint="Exactly as the identity provider sends it, often an id and not the name.">
        {(props) => (
          <>
            <Input {...props} value={value.id} maxLength={253} list={list} onChange={(e) => onChange({ ...value, id: e.target.value })} autoComplete="off" spellCheck={false} />
            <datalist id={list}>{own.provider === value.provider && own.groups.map((g) => <option key={g} value={g} />)}</datalist>
          </>
        )}
      </FormField>
    </div>
  );
}

/** The server refuses new rules for groups of the other kind. One that is there already stays. */
function kindsFor(providers: Schemas['IdentityProvider'][], current: string) {
  const sent = providers.some((p) => p.scim);
  const signedIn = providers.some((p) => !p.scim) || providers.length === 0;
  const both = (sent || current === 'scimGroup') && (signedIn || current === 'group');
  return [
    { value: 'apiKey', label: 'An API key' },
    { value: 'person', label: 'A person' },
    ...(sent || current === 'scimGroup' ? [{ value: 'scimGroup', label: both ? 'A group that the identity provider has sent' : 'A group of people' }] : []),
    ...(signedIn || current === 'group' ? [{ value: 'group', label: both ? 'A group from the sign-in' : 'A group of people' }] : []),
  ];
}

/** Who a rule is for. Without sign-in, keys are the only ones to choose; others stay as they are. */
export function SubjectField({ value, name, onChange, error }: { value: Subject; /** What the subject is called, if known. */ name?: string; onChange: OnChange; error?: string }) {
  const { info, signIn } = useServer();
  const [kept] = useState(value.type);
  if (!signIn && value.type === 'apiKey') return <KeyField value={value} onChange={onChange} error={error} />;
  const kinds = kindsFor(signIn?.providers ?? [], kept);
  if (!signIn || !kinds.some((k) => k.value === value.type)) return <FormField label="Who">{(props) => <p {...props} className="text-13 [overflow-wrap:anywhere]">{subjectText({ ...value, name })}</p>}</FormField>;
  const fromSignIn = signIn.providers.filter((p) => !p.scim || p.id === value.provider);
  const choose = (type: string) => {
    const [only, ...others] = signIn.providers.filter((p) => !p.scim);
    onChange({ type, id: '', ...(type === 'group' && only && others.length === 0 && { provider: only.id }) });
  };
  return (
    <div className="space-y-3">
      <SelectField label="Who" value={value.type} onChange={choose} options={kinds} />
      {value.type === 'apiKey' && <KeyField value={value} onChange={onChange} error={error} />}
      {value.type === 'person' && <PersonField value={value} name={name} providers={signIn.providers} onChange={onChange} error={error} />}
      {value.type === 'scimGroup' && <ScimGroupField value={value} name={name} providers={signIn.providers} onChange={onChange} error={error} />}
      {isReplaced(value, signIn.providers) && (
        <p role="status" className="text-xs text-warn">
          This rule has no effect: {providerName(signIn.providers, value.provider)} now sends its groups by itself, and only those count. Choose one of them instead.
        </p>
      )}
      {value.type === 'group' && <GroupField value={value} providers={fromSignIn} own={{ provider: info?.caller.subject?.provider, groups: info?.caller.groups ?? [] }} onChange={onChange} error={error} />}
    </div>
  );
}
