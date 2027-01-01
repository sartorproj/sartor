import { useState, type FormEvent } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertTriangle } from 'lucide-react';
import { Link, useNavigate } from 'react-router';
import { isAbout, isReplaced, parseRule, roleOptions, ruleDifferences, ruleDraft, ruleSentence, unknownClusters, type AccessRule, type AccessRuleDraft, type AccessRuleInput } from '@/lib/accessRules';
import { useServer } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import { isMissing, isOutdated, isProblem, type Schemas } from '@/lib/v2/client';
import { accessRulesQuery, apiKeysQuery } from '@/lib/v2/queries';
import { Section } from '../detail/primitives';
import { errorMessage } from '../detail/usageQueries';
import { FormField, SelectField, TextField } from '../FormField';
import { ChangedMeanwhile } from '../policies/ChangedMeanwhile';
import { Button } from '../ui/button';
import { Textarea } from '../ui/textarea';
import { SubjectField } from './SubjectField';
import { useRulesChanged } from './useRulesChanged';

async function newest(name: string): Promise<AccessRule | undefined> {
  try {
    return await apiV2.getAccessRule(name);
  } catch (error) {
    if (isMissing(error)) return undefined;
    throw error;
  }
}

/** Why a rule wasn't saved or deleted. */
export function AccessProblem({ error, doing }: { error: unknown; doing: 'save' | 'delete' }) {
  return (
    <p role="alert" className="text-13 text-bad [overflow-wrap:anywhere]">
      {isProblem(error, 'last_admin')
        ? `Nothing was ${doing}d: nobody would have the role admin for all clusters any more, and then nobody could change these rules. First give it to somebody else, with a rule or with "server keys create".`
        : `Could not ${doing} the access rule: ${errorMessage(error)}`}
    </p>
  );
}

/** Warns that a rule is about the caller, or nothing when it isn't. */
export function OwnRule({ subject, caller }: { subject: AccessRule['subject']; caller?: Schemas['Caller'] }) {
  if (!isAbout(subject, caller)) return null;
  return (
    <p role="status" className="flex items-start gap-2 rounded-lg border border-warn/30 bg-warn/10 px-5 py-3 text-13 text-warn">
      <AlertTriangle aria-hidden className="mt-0.5 h-4 w-4 shrink-0" />
      This rule is for {subject.type === 'person' ? 'you' : subject.type !== 'apiKey' ? 'a group that you are in' : 'the API key that this UI uses'}. A change counts at once, and can take away what you see and may do here.
    </p>
  );
}

/** Creates an access rule, or changes the given one. */
export function AccessRuleForm({ rule }: { rule?: AccessRule }) {
  const { info, signIn, clusters, agentsUnavailable } = useServer();
  const client = useQueryClient();
  const navigate = useNavigate();
  const rulesChanged = useRulesChanged();
  const { data: rules } = useQuery(accessRulesQuery());
  const { data: keys } = useQuery(apiKeysQuery());
  // What the form started from. It doesn't follow the server, so that nobody's change is overwritten unseen.
  const [base, setBase] = useState(rule);
  const [draft, setDraft] = useState(() => ruleDraft(rule));
  const [checked, setChecked] = useState(false);
  const [conflict, setConflict] = useState<{ base: AccessRule; current?: AccessRule }>();
  const set = (patch: Partial<AccessRuleDraft>) => setDraft((d) => ({ ...d, ...patch }));

  const { input, errors } = parseRule(draft);
  const name = draft.name.trim();
  if (!rule && rules?.items.some((r) => r.name === name)) errors.name = `There is already an access rule ${name}`;
  const valid = Object.keys(errors).length === 0;
  const shown = checked ? errors : {};

  const save = useMutation({
    mutationFn: async (r: { name: string; input: AccessRuleInput; base?: AccessRule }) => {
      try {
        return await apiV2.saveAccessRule(r.name, r.input, r.base);
      } catch (error) {
        if (!r.base || !isOutdated(error)) throw error;
        setConflict({ base: r.base, current: await newest(r.name) });
        client.invalidateQueries({ queryKey: ['v2', 'access-rules'] });
        return undefined;
      }
    },
    onSuccess: (saved) => {
      if (!saved) return;
      client.setQueryData(['v2', 'access-rule', saved.name], saved);
      rulesChanged();
      navigate('/access', { state: { saved: saved.name } });
    },
  });

  const submit = (event: FormEvent) => {
    event.preventDefault();
    setChecked(true);
    if (valid && !conflict && !save.isPending) save.mutate({ name, input, base });
  };
  const settle = (next: AccessRule | undefined) => {
    setBase(next);
    setConflict(undefined);
    save.reset();
  };
  const discard = () => {
    if (!conflict?.current) return navigate('/access');
    setDraft(ruleDraft(conflict.current));
    settle(conflict.current);
  };

  // The page of a rule says it already for the one who has the rule now.
  const own = !isAbout(base?.subject, info?.caller);
  const unknown = agentsUnavailable || clusters.length === 0 ? [] : unknownClusters(draft.clusters, clusters.map((c) => c.name));
  const subject = { ...input.subject, name: keys?.items.find((k) => input.subject.type === 'apiKey' && k.id === input.subject.id)?.name ?? draft.subjectName };
  return (
    <form onSubmit={submit} noValidate className="space-y-4">
      {own && <OwnRule subject={input.subject} caller={info?.caller} />}
      <Section title="Access rule" description="Rules add up. None takes anything away.">
        <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
          {!rule && <TextField label="Name" value={draft.name} onChange={(v) => set({ name: v })} error={shown.name} hint="It can't be changed later." placeholder="shop-operators" />}
          <SubjectField
            value={draft.subject}
            name={draft.subjectName}
            // A key can never approve.
            onChange={(v, name) => set({ subject: v, subjectName: name, ...(v.type === 'apiKey' && draft.role === 'approver' && { role: '' }) })}
            error={shown.subject}
          />
          <SelectField
            label="Role"
            value={draft.role}
            onChange={(role) => set({ role: role as AccessRuleDraft['role'] })}
            options={roleOptions(draft.subject.type)}
            none={draft.role ? undefined : 'Choose a role'}
            error={shown.role}
            hint={draft.role === 'admin' ? 'A rule gives this role for all clusters and namespaces, never for some.' : undefined}
          />
          <FormField label="Description" error={shown.description}>
            {(props) => <Textarea {...props} value={draft.description} onChange={(e) => set({ description: e.target.value })} placeholder="What it is for" className="min-h-8" />}
          </FormField>
          {draft.role !== 'admin' && (
            <>
              <TextField
                label="Clusters"
                value={draft.clusters}
                onChange={(v) => set({ clusters: v })}
                error={shown.clusters}
                placeholder="All clusters"
                hint={unknown.length > 0 ? <span className="text-warn [overflow-wrap:anywhere]">No cluster is called {unknown.join(', ')} yet. The rule counts once there is one.</span> : 'Names with commas between them. * stands for any characters.'}
              />
              <TextField label="Namespaces" value={draft.namespaces} onChange={(v) => set({ namespaces: v })} error={shown.namespaces} placeholder="Whole clusters" hint="As for clusters. Left empty, it also counts for what isn't in a namespace." />
            </>
          )}
        </div>
        {draft.role && input.subject.id && !isReplaced(input.subject, signIn?.providers) && (
          <p role="status" className="mt-4 rounded-md bg-muted px-3 py-2 text-13 [overflow-wrap:anywhere]">
            {ruleSentence({ ...input, subject })}
          </p>
        )}
      </Section>
      {conflict && (
        <ChangedMeanwhile what="access rule" current={conflict.current} changes={conflict.current ? ruleDifferences(conflict.base, conflict.current) : []} onKeep={() => settle(conflict.current)} onDiscard={discard} />
      )}
      {save.error && <AccessProblem error={save.error} doing="save" />}
      {checked && !valid && (
        <p role="alert" className="text-13 text-bad">
          Correct the fields marked in red.
        </p>
      )}
      <div className="flex flex-wrap items-center gap-2">
        <Button type="submit" disabled={save.isPending || !!conflict}>
          {save.isPending ? 'Saving…' : base ? 'Save rule' : 'Create rule'}
        </Button>
        <Button asChild variant="ghost">
          <Link to="/access">Cancel</Link>
        </Button>
        <span className="text-xs text-muted-foreground">It counts from the next request on.</span>
      </div>
    </form>
  );
}
