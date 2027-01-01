import { useState } from 'react';
import { useMutation } from '@tanstack/react-query';
import { GitPullRequest } from 'lucide-react';
import { mayOverride } from '@/lib/access';
import { webUrl } from '@/lib/changeHistory';
import { blockerTitle, objectText, type ObjectRef } from '@/lib/consolidation';
import { gitFixText } from '@/lib/draining';
import { useServer } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import type { Schemas } from '@/lib/v2/client';
import { errorMessage } from '../detail/usageQueries';
import { TextField } from '../FormField';
import { Button } from '../ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogTitle, DialogTrigger } from '../ui/dialog';

/** Offers the fix of a blocker as a pull request. Nothing where the server can't change it in Git or the caller may not. */
export function FixInGit({ cluster, code, object, fix }: { cluster: string; code: string; object: ObjectRef; fix?: Schemas['ConsolidationFix'] }) {
  const { info } = useServer();
  const [open, setOpen] = useState(false);
  const [path, setPath] = useState('');
  const file = path.trim();
  const propose = useMutation({ mutationFn: () => apiV2.proposeBlockerFix(cluster, { code, object, ...(file && { path: file }) }) });
  if (!fix?.git || info?.missing.some((m) => m.feature === 'gitWriteback') || !mayOverride(info, { cluster, namespace: object.namespace ?? '' })) return null;
  const isBudget = object.kind === 'PodDisruptionBudget';
  const pr = propose.data;
  const url = webUrl(pr?.url);
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (next) propose.reset();
      }}
    >
      <DialogTrigger asChild>
        <Button variant="outline" size="sm" className="mt-2" aria-label={`Fix in Git: ${objectText(object)}`}>
          <GitPullRequest /> Fix in Git
        </Button>
      </DialogTrigger>
      <DialogContent>
        <DialogTitle>Fix “{blockerTitle(code)}” in Git?</DialogTitle>
        <DialogDescription>
          Sartor opens a pull request for {objectText(object)}. {gitFixText(fix.git)} Nothing changes in the cluster until somebody merges it.
        </DialogDescription>
        {fix.warning && <p className="border-l-2 border-warn pl-3 [overflow-wrap:anywhere]">{fix.warning}</p>}
        {pr ? (
          <p role="status" className="border-l-2 border-good pl-3 [overflow-wrap:anywhere]">
            {pr.created ? 'The pull request is open' : 'There is an open pull request for this already'}:{' '}
            {url ? (
              <a href={url} target="_blank" rel="noopener noreferrer" className="text-primary underline underline-offset-2">
                #{pr.number} {pr.title}
                <span className="sr-only"> (opens in a new tab)</span>
              </a>
            ) : (
              `#${pr.number} ${pr.title}`
            )}
          </p>
        ) : (
          <TextField
            label="File in the repository"
            hint={isBudget ? 'A disruption budget is often in another file than its workload. Without one, Sartor looks in the file of the workload.' : 'Only needed when the manifest isn’t where Sartor writes the recommendations.'}
            value={path}
            onChange={setPath}
            placeholder="apps/example/budget.yaml"
          />
        )}
        {propose.error && (
          <p role="alert" className="text-bad [overflow-wrap:anywhere]">
            There is no pull request: {errorMessage(propose.error)}
          </p>
        )}
        <DialogFooter>
          <Button variant="ghost" onClick={() => setOpen(false)}>
            {pr ? 'Close' : 'Cancel'}
          </Button>
          {!pr && (
            <Button disabled={propose.isPending} onClick={() => propose.mutate()}>
              {propose.isPending ? 'Opening…' : 'Open a pull request'}
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
