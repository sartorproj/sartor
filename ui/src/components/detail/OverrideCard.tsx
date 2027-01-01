import { useState, type FormEvent } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { keepsPolicies, mayOverride } from '@/lib/access';
import { actorText } from '@/lib/changePhase';
import { someCanApply } from '@/lib/applying';
import { OVERRIDE_FIELDS, overrideDraft, overrideInput, parseOverride, type Override, type OverrideInput } from '@/lib/overrides';
import { kindSelector, type WorkloadRef } from '@/lib/paths';
import { differences } from '@/lib/policies';
import { useServer } from '@/lib/server';
import { flatten, settingLabel, usedFields, settingValue } from '@/lib/sizing';
import { apiV2 } from '@/lib/v2/api';
import { etagOf, isMissing, isOutdated, isUnavailable, type Schemas } from '@/lib/v2/client';
import { overrideQuery } from '@/lib/v2/queries';
import { ApiCalls } from '../ApiCall';
import { FormField, TextField } from '../FormField';
import { WriteBackFields } from '../generator/WriteBackFields';
import { Pill } from '../ops';
import { ChangedMeanwhile } from '../policies/ChangedMeanwhile';
import { SettingChanges } from '../policies/SettingChanges';
import { SizingFields } from '../policies/SizingFields';
import { Button } from '../ui/button';
import { Label } from '../ui/label';
import { Switch } from '../ui/switch';
import { Textarea } from '../ui/textarea';
import { Section } from './primitives';
import { errorMessage } from './usageQueries';

interface FormProps {
  workload: WorkloadRef;
  override?: Override;
  hasTailoring: boolean;
  analyzed: boolean;
  onClose: () => void;
}

const pathOf = (w: WorkloadRef) => {
  const [cluster, namespace, kind, name] = [w.cluster, w.namespace, kindSelector(w), w.name].map(encodeURIComponent);
  return `/clusters/${cluster}/namespaces/${namespace}/workloads/${kind}/${name}/override${w.component ? `?component=${encodeURIComponent(w.component)}` : ''}`;
};

async function newest(w: WorkloadRef): Promise<Override | undefined> {
  try {
    return await apiV2.getOverride(w);
  } catch (error) {
    if (isMissing(error)) return undefined;
    throw error;
  }
}

function useRefresh(w: WorkloadRef) {
  const client = useQueryClient();
  return (override: Override | null) => {
    client.setQueryData(['v2', 'override', w], override);
    for (const key of ['overrides', 'effective-settings']) client.invalidateQueries({ queryKey: ['v2', key] });
  };
}

function OverridePreview({ changes }: { changes: Schemas['SettingChange'][] }) {
  return (
    <div role="status" aria-label="Preview" className="rounded-md border border-border bg-panel px-4 py-3 text-13">
      <b className="font-semibold">{changes.length === 0 ? 'Nothing changes for this workload: neither its settings nor whether it gets changes.' : 'This workload would get:'}</b>
      {changes.length > 0 && <SettingChanges changes={changes} />}
    </div>
  );
}

function OverrideForm({ workload, override, hasTailoring, analyzed, onClose }: FormProps) {
  const refresh = useRefresh(workload);
  const [base, setBase] = useState(override);
  const [draft, setDraft] = useState(() => overrideDraft(override));
  const [checked, setChecked] = useState(false);
  const [conflict, setConflict] = useState<{ base: Override; current?: Override }>();
  const set = (patch: Partial<typeof draft>) => setDraft((d) => ({ ...d, ...patch }));
  const parsed = parseOverride(draft, base);
  const save = useMutation({
    mutationFn: async ({ input, base }: { input: OverrideInput; base?: Override }) => {
      try {
        return await apiV2.saveOverride(workload, input, base);
      } catch (error) {
        if (!base || !isOutdated(error)) throw error;
        setConflict({ base, current: await newest(workload) });
        return undefined;
      }
    },
    onSuccess: (saved) => {
      if (!saved) return;
      refresh(saved);
      onClose();
    },
  });
  const preview = useMutation({ mutationFn: (input: OverrideInput) => apiV2.previewOverride(workload, input) });
  const same = (input: OverrideInput | undefined) => JSON.stringify(input) === JSON.stringify(parsed.input);
  const current = same(preview.variables) ? preview : undefined;
  const saveError = same(save.variables?.input) ? save.error : undefined;
  const submit = (event: FormEvent) => {
    event.preventDefault();
    setChecked(true);
    if (!parsed.valid || conflict || save.isPending) return;
    if (current?.data) save.mutate({ input: parsed.input, base });
    else preview.mutate(parsed.input);
  };
  const discard = () => {
    refresh(conflict?.current ?? null);
    if (!conflict?.current) return onClose();
    setBase(conflict.current);
    setDraft(overrideDraft(conflict.current));
    setConflict(undefined);
  };
  const keep = () => {
    setBase(conflict?.current);
    setConflict(undefined);
    preview.reset();
  };
  // A Tailoring has its own strategy and file. What an override says about them is still shown, so that it can be removed.
  const used = usedFields(OVERRIDE_FIELDS, someCanApply(useServer()), overrideDraft(base).settings);
  const fields = hasTailoring ? used.filter((f) => !f.path.startsWith('strategy') || draft.settings[f.path] !== undefined) : used;

  return (
    <form onSubmit={submit} noValidate className="space-y-5">
      {!analyzed && (
        <p className="text-13 text-warn">
          Sartor doesn&apos;t analyze this workload, because it has no Tailoring and no policy applies to it. The override is saved, but nothing is written until then.
        </p>
      )}
      <div className="flex items-center gap-2.5">
        <Switch id="override-paused" checked={draft.paused} onCheckedChange={(paused) => set({ paused })} />
        <Label htmlFor="override-paused" className="text-13">
          Paused: no changes for this workload
        </Label>
      </div>
      <FormField label="Reason" hint="Why this workload is different, for those who read it later" error={parsed.reason}>
        {(props) => <Textarea {...props} value={draft.reason} onChange={(e) => set({ reason: e.target.value })} className="min-h-8" />}
      </FormField>
      <SizingFields fields={fields} drafts={draft.settings} onChange={(settings) => set({ settings })} errors={parsed.settings} />
      {(!hasTailoring || draft.hasFile) && (
        <div className="space-y-4">
          <div className="flex items-center gap-2.5">
            <Switch id="override-file" checked={draft.hasFile} onCheckedChange={(hasFile) => set({ hasFile })} />
            <Label htmlFor="override-file" className="text-13">
              Name the file in Git that has the resources
            </Label>
          </div>
          {draft.hasFile && (
            <>
              <WriteBackFields value={draft.file} onChange={(file) => set({ file })} errors={parsed.file} />
              <TextField label="Branch" value={draft.branch} onChange={(branch) => set({ branch })} placeholder="main" hint="The branch to merge into. By default that of the Atelier." />
            </>
          )}
        </div>
      )}
      {conflict && (
        <ChangedMeanwhile what="override" current={conflict.current} changes={conflict.current ? differences(overrideInput(conflict.base), overrideInput(conflict.current)) : []} onKeep={keep} onDiscard={discard} />
      )}
      {current?.data && <OverridePreview changes={current.data.changes} />}
      {(current?.error ?? saveError) && (
        <p role="alert" className="text-13 text-bad [overflow-wrap:anywhere]">
          {current?.error ? 'Could not load the preview, so nothing can be saved' : 'Could not save the override'}: {errorMessage(current?.error ?? saveError)}
        </p>
      )}
      {checked && !parsed.valid && (
        <p role="alert" className="text-13 text-bad">
          {parsed.fileMissing ? 'Fill in the fields of the file that are marked with *.' : 'Correct the fields marked in red.'}
        </p>
      )}
      <div className="flex flex-wrap items-center gap-2">
        <Button type="submit" disabled={save.isPending || preview.isPending || !!conflict}>
          {!current?.data ? (current?.isPending ? 'Loading the preview…' : 'Preview the changes') : save.isPending ? 'Saving…' : base ? 'Save override' : 'Create override'}
        </Button>
        <Button type="button" variant="ghost" onClick={onClose}>
          Cancel
        </Button>
        <span className="text-xs text-muted-foreground">It only changes this workload.{analyzed && ' The new recommendation follows with the next analysis.'}</span>
      </div>
    </form>
  );
}

function DeleteOverride({ workload, override, onClose }: { workload: WorkloadRef; override: Override; onClose: () => void }) {
  const refresh = useRefresh(workload);
  const client = useQueryClient();
  const preview = useQuery({ queryKey: ['v2', 'override-deletion', workload, override.revision], queryFn: () => apiV2.previewOverride(workload), gcTime: 0, retry: false });
  const remove = useMutation({
    mutationFn: () => apiV2.deleteOverride(workload, override),
    onSuccess: () => {
      refresh(null);
      onClose();
    },
    onError: (error) => {
      if (isOutdated(error)) client.invalidateQueries({ queryKey: ['v2', 'override', workload] });
    },
  });
  return (
    <div role="group" aria-label="Delete the override" className="mt-4 rounded-md border border-border bg-panel px-4 py-3 text-13">
      <p className="mb-3">Delete this override? The policies and the Atelier then decide what it sets now.</p>
      {preview.data ? <OverridePreview changes={preview.data.changes} /> : !preview.error && <p role="status" className="text-muted-foreground">Loading what changes…</p>}
      {preview.error && (
        <p role="alert" className="text-bad [overflow-wrap:anywhere]">
          Could not load what changes, so it can&apos;t be deleted: {errorMessage(preview.error)}
        </p>
      )}
      {remove.error && (
        <p role="alert" className="mt-1 text-bad [overflow-wrap:anywhere]">
          {isMissing(remove.error) ? 'Somebody else deleted it already.' : isOutdated(remove.error) ? 'Somebody changed the override after you opened it, so it was not deleted. It is shown as it is now.' : `Could not delete the override: ${errorMessage(remove.error)}`}
        </p>
      )}
      <div className="mt-3 flex gap-2">
        <Button variant="destructive" size="sm" disabled={!preview.data || remove.isPending} onClick={() => remove.mutate()}>
          {remove.isPending ? 'Deleting…' : 'Delete override'}
        </Button>
        <Button variant="ghost" size="sm" onClick={onClose}>
          Cancel
        </Button>
      </div>
    </div>
  );
}

function OverrideValues({ override: o }: { override: Override }) {
  const rows = [...Object.entries(flatten(o.settings)).map(([name, value]) => [settingLabel(name), settingValue(name, value)]), ...(o.writeBack ? [['File in Git', `${o.writeBack.path} in ${o.writeBack.repository}`]] : []), ...(o.writeBack?.autoscaler ? [['Scaling targets in Git', [o.writeBack.autoscaler.path ?? o.writeBack.path, o.writeBack.autoscaler.helmValuePath].filter(Boolean).join(' at ')]] : [])];
  return (
    <div className="space-y-2 text-13">
      {o.paused && <Pill tone="warn">Paused</Pill>}
      <p className="whitespace-pre-line [overflow-wrap:anywhere]">{o.reason ?? <span className="text-muted-foreground">No reason given</span>}</p>
      {rows.length > 0 && (
        <dl className="divide-y divide-border/60">
          {rows.map(([label, value]) => (
            <div key={label} className="flex flex-wrap justify-between gap-x-4 py-1.5">
              <dt className="text-muted-foreground">{label}</dt>
              <dd className="min-w-0 font-mono text-13 [overflow-wrap:anywhere]">{value}</dd>
            </div>
          ))}
        </dl>
      )}
      <p className="text-xs text-muted-foreground [overflow-wrap:anywhere]">
        Changed by {actorText(o.updatedBy)} on {new Date(o.updatedAt).toLocaleString()}
      </p>
    </div>
  );
}

/** What is set for this workload alone. */
export function OverrideCard({ workload, hasTailoring, analyzed }: Omit<FormProps, 'override' | 'onClose'>) {
  const { info } = useServer();
  const [mode, setMode] = useState<'show' | 'edit' | 'delete'>('show');
  const database = keepsPolicies(info);
  const { data: override, error, refetch } = useQuery({ ...overrideQuery(workload), enabled: database });
  const mayWrite = mayOverride(info, workload);
  if (!database || (override === undefined && (!error || isUnavailable(error)))) return null;
  const path = pathOf(workload);
  const close = () => setMode('show');
  return (
    <>
      <Section
        id="override"
        title="Override"
        description={hasTailoring ? 'Settings for this workload alone. They win over policies, but not over its Tailoring.' : 'Settings for this workload alone. They win over policies.'}
        actions={
          mayWrite &&
          override !== undefined &&
          mode === 'show' && (
            <>
              <Button variant="outline" size="sm" onClick={() => setMode('edit')}>
                {override ? 'Edit' : 'Add an override'}
              </Button>
              {override && (
                <Button variant="outline" size="sm" onClick={() => setMode('delete')}>
                  Delete
                </Button>
              )}
            </>
          )
        }
      >
        {override === undefined ? (
          <p role="alert" className="flex flex-wrap items-center gap-3 text-13 text-warn [overflow-wrap:anywhere]">
            Could not load the override: {errorMessage(error)}
            <Button variant="outline" size="sm" onClick={() => refetch()}>
              Retry
            </Button>
          </p>
        ) : mode === 'edit' && mayWrite ? (
          <OverrideForm workload={workload} override={override ?? undefined} hasTailoring={hasTailoring} analyzed={analyzed} onClose={close} />
        ) : override ? (
          <>
            <OverrideValues override={override} />
            {mode === 'delete' && mayWrite && <DeleteOverride workload={workload} override={override} onClose={close} />}
          </>
        ) : (
          <p className="text-13 text-muted-foreground">This workload has no override.</p>
        )}
      </Section>
      {!mayWrite && override !== undefined && (
        <ApiCalls
          title={override ? 'Change or delete the override' : 'Add an override'}
          role="operator"
          calls={
            override
              ? [
                  { title: 'Replaces it, unless somebody changed it since this page was loaded:', request: { method: 'PUT', path, etag: etagOf(override), body: overrideInput(override) } },
                  { title: 'Deletes it:', request: { method: 'DELETE', path, etag: etagOf(override) } },
                ]
              : [{ title: 'Stops the changes for this workload:', request: { method: 'PUT', path, create: true, body: { reason: 'Load test until Friday', paused: true } } }]
          }
        />
      )}
    </>
  );
}
