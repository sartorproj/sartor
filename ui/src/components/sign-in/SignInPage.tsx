import { useState, type FormEvent, type ReactNode } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { LogIn } from 'lucide-react';
import { Navigate, useSearchParams } from 'react-router';
import { loginUrl, needsSignIn, providerProblem, safeReturn, signInError } from '@/lib/session';
import { apiV2 } from '@/lib/v2/api';
import { isProblem } from '@/lib/v2/client';
import { sessionQuery } from '@/lib/v2/queries';
import { errorMessage } from '../detail/usageQueries';
import { FormField } from '../FormField';
import { ServerProblem } from '../ServerGate';
import { Loading } from '../State';
import { Button } from '../ui/button';
import { Input } from '../ui/input';

/** Where to go after a failed attempt succeeds: the address of a failure doesn't say it. */
const RETURN = 'sartor-ui-return';

const kept = {
  get: () => {
    try {
      return sessionStorage.getItem(RETURN);
    } catch {
      return null;
    }
  },
  set: (path: string) => {
    try {
      sessionStorage.setItem(RETURN, path);
    } catch {
      // Without storage, a second attempt ends at the overview.
    }
  },
};

function recoveryProblem(error: unknown): string {
  if (isProblem(error, 'recovery_key_invalid')) return "This isn't the recovery key.";
  if (isProblem(error, 'too_many_attempts')) return 'Too many attempts. Wait a minute and try again.';
  return `Could not use the recovery key: ${errorMessage(error)}`;
}

function Recovery() {
  const client = useQueryClient();
  const [key, setKey] = useState('');
  const recover = useMutation({
    mutationFn: () => apiV2.recover(key.trim()),
    onSuccess: () => client.invalidateQueries({ queryKey: sessionQuery().queryKey }),
  });
  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (key.trim() && !recover.isPending) recover.mutate();
  };
  return (
    <details className="border-t border-border pt-4 text-13 text-muted-foreground">
      <summary className="cursor-pointer select-none hover:text-foreground">Use the recovery key</summary>
      <form onSubmit={submit} className="mt-3 space-y-3">
        <FormField label="Recovery key" error={recover.error ? recoveryProblem(recover.error) : undefined} hint="For when nobody can sign in, or nobody is admin. It makes you admin for one hour.">
          {(props) => <Input {...props} type="password" maxLength={1000} value={key} onChange={(e) => setKey(e.target.value)} autoComplete="off" />}
        </FormField>
        <Button type="submit" variant="outline" disabled={!key.trim() || recover.isPending}>
          {recover.isPending ? 'Checking…' : 'Continue'}
        </Button>
      </form>
    </details>
  );
}

const Card = ({ children }: { children: ReactNode }) => (
  <main className="grid min-h-screen place-items-center bg-background p-4 text-foreground">
    <div className="w-full max-w-sm space-y-4 rounded-lg border border-border bg-card p-6">{children}</div>
  </main>
);

export function SignInPage() {
  const [params] = useSearchParams();
  const { data: session, error, refetch } = useQuery(sessionQuery());
  const code = params.get('error');
  const back = safeReturn(params.get('return') ?? (code ? kept.get() : null));
  if (!session) {
    return error ? (
      <main className="min-h-screen bg-background text-foreground">
        <ServerProblem error={error} onRetry={() => refetch()} />
      </main>
    ) : (
      <main className="min-h-screen bg-background text-foreground">
        <Loading what="how to sign in" />
      </main>
    );
  }
  if (!needsSignIn(session)) return <Navigate to={back} replace />;
  const { providers, recovery } = session.signIn;
  const problem = signInError(code, params.get('provider'), providers);
  return (
    <Card>
      <h1 className="text-lg font-semibold">Sign in to Sartor</h1>
      {problem && (
        <p role="alert" className="rounded-md border border-bad/30 bg-bad/10 px-3 py-2 text-13 text-bad [overflow-wrap:anywhere]">
          {problem}
        </p>
      )}
      {providers.map((p) => {
        const why = providerProblem(p);
        const label = (
          <>
            <LogIn />
            <span className="min-w-0 [overflow-wrap:anywhere]">Sign in with {p.name}</span>
          </>
        );
        const look = 'h-auto min-h-9 w-full whitespace-normal py-2';
        return why ? (
          <div key={p.id} className="space-y-1.5">
            <Button disabled size="lg" className={look} aria-describedby={`why-not-${p.id}`}>
              {label}
            </Button>
            <p id={`why-not-${p.id}`} className="text-13 text-warn [overflow-wrap:anywhere]">
              {why}
            </p>
          </div>
        ) : (
          <Button key={p.id} asChild size="lg" className={look}>
            <a href={loginUrl(p.id, back)} onClick={() => kept.set(back)}>
              {label}
            </a>
          </Button>
        );
      })}
      {providers.length === 0 && <p className="text-13 text-muted-foreground">The server has no identity provider to sign in with.</p>}
      {recovery && <Recovery />}
    </Card>
  );
}
