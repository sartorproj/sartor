import { useState, type FormEvent } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Link, useNavigate } from 'react-router';
import { differences, inputOf, modeText, parsePolicy, policyDraft, type Policy, type PolicyDraft, type PolicyInput } from '@/lib/policies';
import { policyClusters } from '@/lib/access';
import { someCanApply } from '@/lib/applying';
import { useServer } from '@/lib/server';
import { keepsApprovals } from '@/lib/approval';
import { APPLY_WITH, GUARDRAIL_FIELDS, isApprovalField, SETTING_FIELDS, usedFields } from '@/lib/sizing';
import { apiV2 } from '@/lib/v2/api';
import { isMissing, isOutdated, isProblem, ProblemError } from '@/lib/v2/client';
import { policiesQuery, policyPresetsQuery } from '@/lib/v2/queries';
import { errorMessage } from '../detail/usageQueries';
import { FormField, SelectField, TextField } from '../FormField';
import { StepPanel } from '../Steps';
import { Button } from '../ui/button';
import { Label } from '../ui/label';
import { Switch } from '../ui/switch';
import { Textarea } from '../ui/textarea';
import { ChangedMeanwhile } from './ChangedMeanwhile';
import { Overruled } from './Overruled';
import { PolicyPreview } from './PolicyPreview';
import { ScopeFields } from './ScopeFields';
import { PolicySummary } from './PolicySummary';
import { SizingFields } from './SizingFields';

const MODES = ['write', 'recommend'].map((value) => ({ value, label: modeText(value) }));

const APPLYING = ['applyWith', 'applyAutomatically'];
const APPLY_WITH_FIELD = SETTING_FIELDS.filter((f) => f.path === 'applyWith');
const AUTOMATIC = SETTING_FIELDS.find((f) => f.path === 'applyAutomatically')!;
const MORE_FIELDS = SETTING_FIELDS.filter((f) => !APPLYING.includes(f.path));

interface Request {
  name: string;
  input: PolicyInput;
  base?: Policy;
}

const keyOf = (r: Request) => JSON.stringify([r.name, r.input, r.base?.revision]);

async function newest(name: string): Promise<Policy | undefined> {
  try {
    return await apiV2.getPolicy(name);
  } catch (error) {
    if (isMissing(error)) return undefined;
    throw error;
  }
}

/** Creates a policy, or changes the given one. */
export function PolicyForm({ policy }: { policy?: Policy }) {
  const server = useServer();
  const { info, signIn } = server;
  const clusters = policyClusters(info);
  const client = useQueryClient();
  const navigate = useNavigate();
  const { data: policies } = useQuery(policiesQuery());
  const { data: presets } = useQuery(policyPresetsQuery());
  // What the form started from. It doesn't follow the server, so that nobody's change is overwritten unseen.
  const [base, setBase] = useState(policy);
  const [draft, setDraft] = useState<PolicyDraft>(() => policyDraft(policy, clusters));
  const [checked, setChecked] = useState(false);
  const [conflict, setConflict] = useState<{ base: Policy; current?: Policy }>();
  const set = (patch: Partial<PolicyDraft>) => setDraft((d) => ({ ...d, ...patch }));

  const others = policies?.items ?? [];
  const { input, errors, valid: fieldsValid } = parsePolicy(draft, base, others, clusters);
  // Without this a new policy with the name of an existing one would show what replacing that one changes.
  const exists = !policy && others.some((p) => p.name === draft.name.trim());
  const valid = fieldsValid && !exists;
  const request: Request = { name: draft.name.trim(), input, base };
  const preview = useMutation({ mutationFn: (r: Request) => apiV2.previewPolicy(r.name, r.input) });
  const current = preview.variables && keyOf(preview.variables) === keyOf(request) ? preview : undefined;

  const save = useMutation({
    mutationFn: async (r: Request) => {
      try {
        return await apiV2.savePolicy(r.name, r.input, r.base);
      } catch (error) {
        if (!r.base || !isOutdated(error)) throw error;
        setConflict({ base: r.base, current: await newest(r.name) });
        client.invalidateQueries({ queryKey: ['v2', 'policies'] });
        return undefined;
      }
    },
    onSuccess: (saved) => {
      if (!saved) return;
      client.setQueryData(['v2', 'policy', saved.name], saved);
      for (const key of ['policies', 'effective-settings']) client.invalidateQueries({ queryKey: ['v2', key] });
      navigate(`/policies/${encodeURIComponent(saved.name)}`, { state: { saved: true } });
    },
    onError: (error) => {
      if (isProblem(error, 'priority_taken')) client.invalidateQueries({ queryKey: ['v2', 'policies'] });
    },
  });

  const submit = (event: FormEvent) => {
    event.preventDefault();
    setChecked(true);
    if (!valid || conflict || save.isPending) return;
    if (current?.data) save.mutate(request);
    else preview.mutate(request);
  };

  const discard = () => {
    if (!conflict?.current) {
      navigate('/policies');
      return;
    }
    setBase(conflict.current);
    setDraft(policyDraft(conflict.current));
    setConflict(undefined);
    save.reset();
  };
  const keep = () => {
    setBase(conflict?.current);
    setConflict(undefined);
    save.reset();
  };

  // What the policy has already stays visible, so that it can be taken away.
  const guardrailFields = GUARDRAIL_FIELDS.filter((f) => !isApprovalField(f) || keepsApprovals(info, signIn) || Object.keys(draft.guardrails).some((path) => path.startsWith('approval.')));
  const shown = checked ? errors : { settings: errors.settings, guardrails: errors.guardrails, priority: errors.priority?.startsWith('The policy') ? errors.priority : undefined };
  const preset = presets?.items.find((p) => p.name === draft.preset);
  const taken = others.filter((p) => p.name !== request.name);
  const error = current?.error ?? (save.variables && keyOf(save.variables) === keyOf(request) ? save.error : undefined);

  const settingsSet = MORE_FIELDS.filter((f) => draft.settings[f.path]?.trim()).length;
  const saved = policyDraft(base);
  const applies = someCanApply(server);
  const nameError = exists ? `There is already a policy ${draft.name.trim()}` : shown.name;
  const openSettings = checked && MORE_FIELDS.some((f) => errors.settings[f.path]);
  return (
    <form onSubmit={submit} noValidate className="grid grid-cols-1 items-start gap-4 xl:grid-cols-[minmax(0,1fr)_20rem]">
      <div className="grid min-w-0 gap-4">
        <StepPanel number={1} title={policy ? 'What it is for' : 'Name'}>
          <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
            {!policy && <TextField label="Name" value={draft.name} onChange={(name) => set({ name })} error={nameError} hint="It can't be changed later." placeholder="keep-it-safe" />}
            <FormField label="Description" error={shown.description}>
              {(props) => <Textarea {...props} value={draft.description} onChange={(e) => set({ description: e.target.value })} placeholder="What it is for" className="min-h-8" />}
            </FormField>
          </div>
        </StepPanel>
        <StepPanel number={2} title="Workloads">
          <ScopeFields include={draft.include} exclude={draft.exclude} onInclude={(include) => set({ include })} onExclude={(exclude) => set({ exclude })} includeError={shown.include} excludeError={shown.exclude} />
        </StepPanel>
        <StepPanel number={3} title="Changes and limits">
          <div className="grid gap-4">
            <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
              <SelectField label="Changes" value={draft.mode} onChange={(mode) => set({ mode })} options={MODES} none="Left to other policies" hint="Where several policies match, the one with the highest priority decides. What a Tailoring, an override or an annotation turned off stays off." />
              <SelectField
                label="Preset"
                value={draft.preset}
                onChange={(p) => set({ preset: p })}
                options={presets?.items.map((p) => ({ value: p.name, label: p.name })) ?? []}
                none="None"
                hint={preset?.description ?? 'Has values for what is left out below.'}
              />
              {usedFields(APPLY_WITH_FIELD, applies, saved.settings).length > 0 && (
                <SelectField
                  label="Apply changes with"
                  value={draft.settings.applyWith ?? ''}
                  error={shown.settings.applyWith}
                  onChange={(applyWith) => set({ settings: { ...draft.settings, applyWith, ...(applyWith !== 'agent' && { applyAutomatically: '' }) } })}
                  options={APPLY_WITH}
                  none="Left to other policies"
                  hint="The agent gives the values to running pods. It needs that right, and a cluster that can change running pods, which its page shows."
                />
              )}
              {(draft.settings.applyWith === 'agent' || !!draft.settings.applyAutomatically) && (
                <SelectField
                  label={AUTOMATIC.label}
                  value={draft.settings.applyAutomatically ?? ''}
                  error={shown.settings.applyAutomatically}
                  onChange={(applyAutomatically) => set({ settings: { ...draft.settings, applyAutomatically } })}
                  options={AUTOMATIC.options!}
                  none="Left to other policies"
                  hint={AUTOMATIC.hint}
                />
              )}
            </div>
            <fieldset className="min-w-0">
              <legend className="font-medium">Guardrails</legend>
              <p className="mb-3 mt-1 text-13 text-muted-foreground">Limits for what Sartor recommends and writes. Those of all matching policies apply, and the strictest wins.</p>
              <SizingFields fields={usedFields(guardrailFields, applies, saved.guardrails)} drafts={draft.guardrails} onChange={(guardrails) => set({ guardrails })} errors={shown.guardrails} preset={preset?.guardrails} />
            </fieldset>
          </div>
        </StepPanel>
        <StepPanel number={4} title="More settings" state="later" word={settingsSet > 0 ? `${settingsSet} set` : undefined}>
          <details open={openSettings || undefined}>
            <summary className="w-fit cursor-pointer select-none py-1 font-medium text-primary hover:underline">Strategy, usage and limits</summary>
            <p className="mb-3 mt-2 text-13 text-muted-foreground">What isn&apos;t set is decided by the next policy, or the Atelier. A Tailoring and an override win over policies.</p>
            <SizingFields fields={MORE_FIELDS} drafts={draft.settings} onChange={(settings) => set({ settings })} errors={shown.settings} preset={preset?.settings} />
          </details>
        </StepPanel>
        <StepPanel number={5} title="Order">
          <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
            <TextField label="Priority" value={draft.priority} onChange={(priority) => set({ priority })} error={shown.priority} inputMode="numeric" placeholder="100" hint="The highest one wins. Each policy has its own." />
            <div className="flex items-start gap-2.5 md:pt-6">
              <Switch id="policy-enabled" checked={draft.enabled} onCheckedChange={(enabled) => set({ enabled })} aria-describedby="policy-enabled-note" />
              <div>
                <Label htmlFor="policy-enabled">Enabled</Label>
                <p id="policy-enabled-note" className="mt-1 text-13 text-muted-foreground">
                  Off keeps the policy without using it.
                </p>
              </div>
            </div>
          </div>
        </StepPanel>

        <Overruled policy={{ ...input, scope: input.scope ?? {} }} others={taken} />
        {current?.data && <PolicyPreview preview={current.data} />}
        {conflict && (
          <ChangedMeanwhile what="policy" current={conflict.current} changes={conflict.current ? differences(inputOf(conflict.base), inputOf(conflict.current)) : []} onKeep={keep} onDiscard={discard} />
        )}
        {!!error && (
          <p role="alert" className="text-bad [overflow-wrap:anywhere]">
            {current?.error ? 'Could not load the preview, so nothing can be saved' : 'Could not save the policy'}: {isProblem(error, 'approvals_unavailable') ? 'nobody can sign in to this server, so nobody could approve anything.' : errorMessage(error)}
            {error instanceof ProblemError && error.policy && (
              <>
                {' '}
                <Link to={`/policies/${encodeURIComponent(error.policy)}`} className="underline underline-offset-2">
                  {error.policy}
                </Link>{' '}
                has it.
              </>
            )}
          </p>
        )}
        {checked && !valid && (
          <p role="alert" className="text-bad">
            Correct the fields marked in red.
          </p>
        )}
        <div className="flex flex-wrap items-center gap-2">
          {current?.data ? (
            <Button type="submit" disabled={save.isPending || !!conflict}>
              {save.isPending ? 'Saving…' : base ? 'Save policy' : 'Create policy'}
            </Button>
          ) : (
            <Button type="submit" disabled={preview.isPending || !!conflict}>
              {current?.isPending ? 'Loading the preview…' : 'Preview the changes'}
            </Button>
          )}
          <Button asChild variant="ghost">
            <Link to={policy ? `/policies/${encodeURIComponent(policy.name)}` : '/policies'}>Cancel</Link>
          </Button>
          {!current?.data && <span className="text-13 text-muted-foreground">You can save after you have seen which workloads change.</span>}
        </div>
      </div>
      <PolicySummary name={request.name} input={input} others={taken} />
    </form>
  );
}
