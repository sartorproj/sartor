import { useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { actorText } from '@/lib/changePhase';
import { formErrors, formOf, mayChangeDraining, minutes, MODES, modeOf, settingsOf, type Draining, type Form } from '@/lib/draining';
import { pluralCount, when } from '@/lib/format';
import { useServer } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import { errorMessage } from '../detail/usageQueries';
import { SelectField, TextField } from '../FormField';
import { Pill } from '../ops';
import { Panel } from '../Page';
import { SettingRow } from '../SettingRow';
import { Button } from '../ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogTitle, DialogTrigger } from '../ui/dialog';
import { Label } from '../ui/label';
import { Switch } from '../ui/switch';

const OPTIONS = Object.entries(MODES).map(([value, { label }]) => ({ value, label }));

function Edit({ draining: d }: { draining: Draining }) {
  const client = useQueryClient();
  const [open, setOpen] = useState(false);
  const [form, setForm] = useState<Form>(() => formOf(d.settings));
  const change = (part: Partial<Form>) => setForm((now) => ({ ...now, ...part }));
  const errors = formErrors(form);
  const save = useMutation({
    mutationFn: () => apiV2.putDraining(d.cluster, settingsOf(form)),
    onSuccess: (now) => {
      client.setQueryData(['v2', 'draining', d.cluster], now);
      setOpen(false);
    },
  });
  const impossible = form.mode === 'on' && !d.canStart;
  const stops = form.mode !== 'on' && !!d.current && ['starting', 'running'].includes(d.current.state);
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (!next) return;
        save.reset();
        setForm(formOf(d.settings));
      }}
    >
      <DialogTrigger asChild>
        <Button variant="outline" size="sm">
          Change
        </Button>
      </DialogTrigger>
      <DialogContent>
        <DialogTitle>Emptying nodes in {d.cluster}</DialogTitle>
        <DialogDescription>{modeOf(form.mode).text} Saving withdraws a plan that waits.</DialogDescription>
        <SelectField label="Mode" value={form.mode} onChange={(mode) => change({ mode: mode as Form['mode'] })} options={OPTIONS} error={impossible ? 'This server changes nothing in clusters. Start it with --enable-git-writeback first.' : undefined} />
        {form.mode === 'on' && (
          <p className="border-l-2 border-warn pl-3">
            Pods are restarted on other nodes. Evicted pods can’t be put back: to roll back, Sartor stops and uncordons the node, and the pods stay where they are by then.
          </p>
        )}
        {stops && <p className="border-l-2 border-warn pl-3">{d.current!.node} is being emptied. This stops it.</p>}
        <TextField label="Nodes in 24 hours" hint="At most. It is always one at a time." inputMode="numeric" value={form.nodes} onChange={(nodes) => change({ nodes })} error={errors.nodes} />
        <TextField label="Minutes for pods to get ready" hint="After that Sartor rolls back, and empties no other node until somebody saves this again." inputMode="numeric" value={form.ready} onChange={(ready) => change({ ready })} error={errors.ready} />
        <TextField label="Minutes for the autoscaler to remove the node" hint="After that the node is uncordoned." inputMode="numeric" value={form.removal} onChange={(removal) => change({ removal })} error={errors.removal} />
        <div className="flex items-center gap-3">
          <Switch id="drain-self" checked={form.self} onCheckedChange={(self) => change({ self })} />
          <Label htmlFor="drain-self" className="text-13">
            Whoever asked for a plan can also approve it
          </Label>
        </div>
        {save.error && (
          <p role="alert" className="text-bad [overflow-wrap:anywhere]">
            Nothing was saved: {errorMessage(save.error)}
          </p>
        )}
        <DialogFooter>
          <Button variant="ghost" onClick={() => setOpen(false)}>
            Cancel
          </Button>
          <Button disabled={save.isPending || impossible || Object.values(errors).some(Boolean)} onClick={() => save.mutate()}>
            {save.isPending ? 'Saving…' : 'Save'}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** Whether nodes are emptied in the cluster, and the limits. Only its admins change them. */
export function DrainSettings({ draining: d }: { draining: Draining }) {
  const { info } = useServer();
  const { settings: s } = d;
  const mode = modeOf(s.mode);
  const may = mayChangeDraining(info, d.cluster);
  return (
    <Panel title="Settings" note={may && <Edit draining={d} />} flush>
      <ul>
        <SettingRow name="Empty nodes" value={<Pill tone={mode.tone}>{mode.label}</Pill>}>
          {mode.text}
        </SettingRow>
        <SettingRow name="At most" value={`${pluralCount(s.maxNodesPerDay, 'node')} in 24 hours`}>
          One after the other
        </SettingRow>
        <SettingRow name="Pods get ready" value={`within ${minutes(s.readyTimeoutSeconds)}`}>
          Otherwise it rolls back
        </SettingRow>
        <SettingRow name="Node is removed" value={`within ${minutes(s.removalTimeoutSeconds)}`}>
          Otherwise it is uncordoned
        </SettingRow>
        <SettingRow name="Own plans" value={s.allowSelfApproval ? 'Can be approved' : 'Somebody else approves'} />
      </ul>
      <p className="border-t border-border px-4 py-3 text-xs text-muted-foreground [overflow-wrap:anywhere]">
        {d.settingsBy && d.settingsAt ? `Saved by ${actorText(d.settingsBy)} on ${when(d.settingsAt)}.` : 'Nobody has changed this yet.'}
        {!may && ' Only an admin of the whole cluster can change it.'}
      </p>
    </Panel>
  );
}
