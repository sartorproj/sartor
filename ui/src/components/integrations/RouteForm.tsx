import { useState, type FormEvent } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Plus, X } from 'lucide-react';
import { Link, useNavigate } from 'react-router';
import { errorMessage } from '@/components/detail/usageQueries';
import { FormField, SelectField, TextField } from '@/components/FormField';
import { Panel } from '@/components/Page';
import { ChangedMeanwhile } from '@/components/policies/ChangedMeanwhile';
import { Button } from '@/components/ui/button';
import { Label } from '@/components/ui/label';
import { Switch } from '@/components/ui/switch';
import { Textarea } from '@/components/ui/textarea';
import { matchText, MAX_DESTINATIONS, parseRoute, routeDifferences, routeDraft, type AlertRoute, type DestinationDraft, type RouteDraft } from '@/lib/alertRoutes';
import { SEVERITY_OPTIONS } from '@/lib/alerts';
import type { Integration } from '@/lib/integrations';
import { apiV2 } from '@/lib/v2/api';
import { isMissing, isOutdated } from '@/lib/v2/client';

const LIST = '/integrations/routes';

async function newest(name: string): Promise<AlertRoute | undefined> {
  try {
    return await apiV2.getAlertRoute(name);
  } catch (error) {
    if (isMissing(error)) return undefined;
    throw error;
  }
}

function DestinationFields({ label, value, onChange, services, none, onRemove }: { label: string; value: DestinationDraft; onChange: (value: DestinationDraft) => void; services: Integration[]; none?: string; onRemove?: () => void }) {
  return (
    <fieldset className="flex min-w-0 flex-wrap items-end gap-3">
      <legend className="sr-only">{label}</legend>
      <div className="w-full sm:w-52">
        <SelectField label="Service" value={value.integration} onChange={(integration) => onChange({ ...value, integration })} options={services.map((s) => ({ value: s.id, label: s.state === 'notConfigured' ? `${s.name} (not set up)` : s.name }))} none={none ?? 'Choose one'} />
      </div>
      <div className="min-w-0 flex-1 basis-40">
        <TextField label="Channel ID" value={value.channel} onChange={(channel) => onChange({ ...value, channel })} placeholder="The default channel" />
      </div>
      {onRemove && (
        <Button type="button" variant="ghost" size="icon" aria-label={`Remove ${label.toLowerCase()}`} onClick={onRemove}>
          <X aria-hidden />
        </Button>
      )}
    </fieldset>
  );
}

/** Creates a route, or changes the given one. */
export function RouteForm({ route, routes, services }: { route?: AlertRoute; routes: AlertRoute[]; services: Integration[] }) {
  const client = useQueryClient();
  const navigate = useNavigate();
  // What the form started from. It doesn't follow the server, so that nobody's change is overwritten unseen.
  const [base, setBase] = useState(route);
  const [draft, setDraft] = useState<RouteDraft>(() => routeDraft(route, routes));
  const [checked, setChecked] = useState(false);
  const [conflict, setConflict] = useState<{ base: AlertRoute; current?: AlertRoute }>();
  const set = (patch: Partial<RouteDraft>) => setDraft((d) => ({ ...d, ...patch }));
  const { input, errors, valid } = parseRoute(draft, route ? routes.filter((r) => r.name !== route.name) : routes, !route);
  const shown = checked ? errors : {};
  const messaging = services.filter((s) => s.kinds.includes('messaging'));

  const save = useMutation({
    mutationFn: async () => {
      const name = draft.name.trim();
      try {
        return await apiV2.saveAlertRoute(name, input, base);
      } catch (error) {
        if (!base || !isOutdated(error)) throw error;
        setConflict({ base, current: await newest(name) });
        return undefined;
      }
    },
    onSettled: () => client.invalidateQueries({ queryKey: ['v2', 'alert-routes'] }),
    onSuccess: (saved) => {
      if (!saved) return;
      client.setQueryData(['v2', 'alert-route', saved.name], saved);
      navigate(LIST);
    },
  });

  const submit = (event: FormEvent) => {
    event.preventDefault();
    setChecked(true);
    if (valid && !conflict && !save.isPending) save.mutate();
  };
  const discard = () => {
    if (!conflict?.current) {
      navigate(LIST);
      return;
    }
    setBase(conflict.current);
    setDraft(routeDraft(conflict.current));
    setConflict(undefined);
  };
  const keep = () => {
    setBase(conflict?.current);
    setConflict(undefined);
  };
  const setDestination = (i: number, value: DestinationDraft) => set({ destinations: draft.destinations.map((d, n) => (n === i ? value : d)) });

  return (
    <form onSubmit={submit} noValidate className="grid grid-cols-[minmax(0,1fr)] gap-4">
      <Panel title="Route">
        <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
          {!route && <TextField label="Name" value={draft.name} onChange={(name) => set({ name })} error={shown.name} hint="It can't be changed later." placeholder="payments-on-call" />}
          <TextField label="Position" value={draft.position} onChange={(position) => set({ position })} error={shown.position} inputMode="numeric" hint="The lowest comes first. The first route that matches decides." />
          <FormField label="Description" error={shown.description}>
            {(props) => <Textarea {...props} value={draft.description} onChange={(e) => set({ description: e.target.value })} placeholder="Who this is for" className="min-h-8" />}
          </FormField>
          <div className="grid content-start gap-3">
            <div className="flex items-center gap-2.5">
              <Switch id="route-enabled" checked={draft.enabled} onCheckedChange={(enabled) => set({ enabled })} />
              <Label htmlFor="route-enabled">Enabled</Label>
            </div>
            <div className="flex items-center gap-2.5">
              <Switch id="route-continue" checked={draft.continue} onCheckedChange={(value) => set({ continue: value })} />
              <Label htmlFor="route-continue">Later routes count too</Label>
            </div>
          </div>
        </div>
      </Panel>
      <Panel title="Which alerts" note="What you leave out doesn't matter">
        <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
          <fieldset className="md:col-span-2">
            <legend className="text-13 font-medium">Severity</legend>
            <div className="mt-1 flex flex-wrap gap-x-5">
              {SEVERITY_OPTIONS.map((o) => (
                <label key={o.value} className="flex min-h-8 items-center gap-2 pointer-coarse:min-h-11">
                  <input
                    type="checkbox"
                    className="size-4 accent-primary"
                    checked={draft.severities.includes(o.value)}
                    onChange={(e) => set({ severities: e.target.checked ? [...draft.severities, o.value] : draft.severities.filter((s) => s !== o.value) })}
                  />
                  {o.label}
                </label>
              ))}
            </div>
          </fieldset>
          <TextField label="Clusters" value={draft.clusters} onChange={(clusters) => set({ clusters })} placeholder="prod-east, prod-west" hint="Separated by commas" />
          <TextField label="Namespaces" value={draft.namespaces} onChange={(namespaces) => set({ namespaces })} placeholder="shop, payments" hint="Separated by commas" />
          <TextField label="Services that send the alert" value={draft.receivers} onChange={(receivers) => set({ receivers })} placeholder="alertmanager" hint="Their IDs, separated by commas" error={shown.match} />
          <FormField label="Labels" error={shown.labels} hint="One in each line. The value has to be exactly this.">
            {(props) => <Textarea {...props} value={draft.labels} onChange={(e) => set({ labels: e.target.value })} placeholder="team=payments" className="min-h-16 font-mono text-13" spellCheck={false} />}
          </FormField>
        </div>
        <p className="mt-4 border-t border-border pt-3 [overflow-wrap:anywhere]">
          <span className="text-muted-foreground">So it is for: </span>
          {matchText(input.match)}
        </p>
      </Panel>
      <Panel title="Where messages go">
        <div className="grid grid-cols-[minmax(0,1fr)] gap-4">
          {messaging.length === 0 && <p className="text-muted-foreground">This server knows no service for messages.</p>}
          {draft.destinations.map((d, i) => (
            <DestinationFields key={i} label={`Destination ${i + 1}`} value={d} onChange={(value) => setDestination(i, value)} services={messaging} onRemove={() => set({ destinations: draft.destinations.filter((_, n) => n !== i) })} />
          ))}
          {draft.destinations.length === 0 && <p className="text-muted-foreground">Without a destination nobody gets a message about these alerts.</p>}
          {shown.destinations && <p role="alert" className="text-13 text-bad">{shown.destinations}</p>}
          {draft.destinations.length < MAX_DESTINATIONS && (
            <div>
              <Button type="button" variant="outline" size="sm" onClick={() => set({ destinations: [...draft.destinations, { integration: '', channel: '' }] })}>
                <Plus aria-hidden />
                Add a destination
              </Button>
            </div>
          )}
          <div className="grid gap-2 border-t border-border pt-4">
            <p className="font-medium">If a message can&apos;t be sent for 5 minutes, send it here</p>
            <DestinationFields label="Fallback" value={draft.fallback} onChange={(fallback) => set({ fallback })} services={messaging} none="Nowhere" />
            {shown.fallback && <p role="alert" className="text-13 text-bad">{shown.fallback}</p>}
          </div>
        </div>
      </Panel>
      {conflict && <ChangedMeanwhile what="route" current={conflict.current} changes={conflict.current ? routeDifferences(conflict.base, conflict.current) : []} onKeep={keep} onDiscard={discard} />}
      {save.isError && !conflict && <p role="alert" className="text-bad [overflow-wrap:anywhere]">Could not save the route: {errorMessage(save.error)}</p>}
      {checked && !valid && <p role="alert" className="text-bad">Correct the fields marked in red.</p>}
      <div className="flex flex-wrap gap-2">
        <Button type="submit" disabled={save.isPending || !!conflict}>{save.isPending ? 'Saving…' : base ? 'Save route' : 'Create route'}</Button>
        <Button asChild variant="ghost"><Link to={LIST}>Cancel</Link></Button>
      </div>
    </form>
  );
}
