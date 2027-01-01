import { useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Undo2 } from 'lucide-react';
import { errorMessage } from '@/components/detail/usageQueries';
import { FormField } from '@/components/FormField';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogTitle, DialogTrigger } from '@/components/ui/dialog';
import { Textarea } from '@/components/ui/textarea';
import { UNDO_WAITS, type Place } from '@/lib/applying';
import { apiV2 } from '@/lib/v2/api';
import { useApplyingRefresh } from './useApplyingRefresh';

export const MAX_REASON = 1000;

/** Undoes one change that the agent applied, after a question. There is none for a whole cluster: a stop is for that. */
export function UndoButton({ change, workload, size, rest, waits }: { change: string; /** "shop/checkout-api" */ workload: string; size?: 'sm'; /** Sartor itself undid a part of it already. */ rest?: boolean; waits?: Place['undoWaits'] }) {
  const client = useQueryClient();
  const refresh = useApplyingRefresh();
  const [open, setOpen] = useState(false);
  const [message, setMessage] = useState('');
  const text = message.trim();
  const tooLong = text.length > MAX_REASON;
  const undo = useMutation({
    mutationFn: () => apiV2.undoChange(change, text),
    onSuccess: (now) => {
      client.setQueryData(['v2', 'change', change], (before: object | undefined) => before && { ...before, ...now });
      setOpen(false);
      return refresh(now.workload.cluster);
    },
  });
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (next) undo.reset();
      }}
    >
      <DialogTrigger asChild>
        <Button variant="outline" size={size} aria-label={size && `Undo the change of ${workload}`}>
          <Undo2 /> Undo
        </Button>
      </DialogTrigger>
      <DialogContent>
        <DialogTitle>
          Undo {rest && 'the rest of '}the change of {workload}?
        </DialogTitle>
        <DialogDescription>
          New pods start with the values of the workload again. That takes back earlier changes of the agent too. Running pods get these values as far as that works without a restart. Nobody has to approve it.
        </DialogDescription>
        {waits && <p className="border-l-2 border-warn pl-3">{UNDO_WAITS[waits]}</p>}
        <p className="border-l-2 border-warn pl-3">If one of the changes raised the memory of a workload that ran out of it, that can happen again.</p>
        <FormField label="Why" hint="Not needed. Everybody who can see the change can read it." error={tooLong ? `At most ${MAX_REASON} characters` : undefined}>
          {(props) => <Textarea {...props} value={message} onChange={(e) => setMessage(e.target.value)} className="min-h-14" />}
        </FormField>
        {undo.error && (
          <p role="alert" className="text-bad [overflow-wrap:anywhere]">
            Could not undo it: {errorMessage(undo.error)}
          </p>
        )}
        <DialogFooter>
          <Button variant="ghost" onClick={() => setOpen(false)}>
            Cancel
          </Button>
          <Button variant="destructive" disabled={undo.isPending || tooLong} onClick={() => undo.mutate()}>
            {undo.isPending ? 'Asking the agent…' : 'Undo the change'}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
