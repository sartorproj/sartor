import { useQuery } from '@tanstack/react-query';
import { ChevronsUpDown, CircleUser, KeySquare, LogOut } from 'lucide-react';
import { Link } from 'react-router';
import { cn } from '@/lib/utils';
import { useServer } from '@/lib/server';
import { hasSession, providerName } from '@/lib/session';
import { sessionQuery } from '@/lib/v2/queries';
import { errorMessage } from '../detail/usageQueries';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '../ui/dropdown-menu';
import { useSignOut } from './useSignOut';

/** Who is signed in, and what only they can do. Nothing for a UI without sign-in. */
export function UserMenu({ onPick, collapsed = false }: { /** After a page was chosen, to close what the menu is in. */ onPick?: () => void; collapsed?: boolean }) {
  const { signIn } = useServer();
  const caller = useQuery(sessionQuery()).data?.caller;
  const signOut = useSignOut();
  if (!signIn || !caller || !hasSession(caller)) return null;
  const { subject, credential, expiresAt } = caller;
  const name = subject?.name ?? 'Signed in';
  const provider = providerName(signIn.providers, subject?.provider);
  return (
    <DropdownMenu>
      <DropdownMenuTrigger
        title={name}
        aria-label={`Account of ${name}`}
        className="flex h-9 w-full items-center gap-2 rounded-md px-1.5 text-left text-muted-foreground hover:bg-hover hover:text-foreground focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring data-[state=open]:bg-hover pointer-coarse:h-11"
      >
        <CircleUser aria-hidden className="size-4 shrink-0" />
        <span className={cn('min-w-0 flex-1 truncate', collapsed && 'sr-only')}>{name}</span>
        {!collapsed && <ChevronsUpDown aria-hidden className="size-3.5 shrink-0" />}
      </DropdownMenuTrigger>
      <DropdownMenuContent side="top" align="start" className="w-64 max-w-[calc(100vw-3rem)]">
        <div className="space-y-0.5 px-2 py-1.5 text-xs text-muted-foreground [overflow-wrap:anywhere]">
          <p className="text-sm font-medium text-foreground">{name}</p>
          {subject?.email && <p>{subject.email}</p>}
          {credential === 'recovery' ? <p>With the recovery key</p> : provider && <p>Signed in with {provider}</p>}
          {expiresAt && <p>Until {new Date(expiresAt).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' })}</p>}
        </div>
        <DropdownMenuSeparator />
        {credential === 'session' && (
          <DropdownMenuItem asChild>
            <Link to="/personal-tokens" onClick={onPick}>
              <KeySquare /> Personal tokens
            </Link>
          </DropdownMenuItem>
        )}
        <DropdownMenuItem
          disabled={signOut.isPending || signOut.isSuccess}
          onSelect={(event) => {
            event.preventDefault();
            signOut.mutate();
          }}
        >
          <LogOut /> {signOut.isPending || signOut.isSuccess ? 'Signing out…' : 'Sign out'}
        </DropdownMenuItem>
        {signOut.error && (
          <p role="alert" className="px-2 py-1.5 text-xs text-bad [overflow-wrap:anywhere]">
            You are still signed in: {errorMessage(signOut.error)}
          </p>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
