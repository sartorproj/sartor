import { AlertTriangle } from 'lucide-react';
import { mayManageAccess } from '@/lib/access';
import { useServer } from '@/lib/server';
import { providerAdvice } from '@/lib/session';

/** What an admin should do about the identity providers that people sign in with. Nothing for anybody else. */
export function ProviderNotices() {
  const { info, signIn } = useServer();
  if (!mayManageAccess(info)) return null;
  return signIn?.providers.map((p) => {
    const advice = providerAdvice(p);
    return (
      advice && (
        <div key={p.id} role="status" className="flex items-start gap-2 rounded-lg border border-warn/30 bg-warn/10 px-5 py-3 text-13 text-warn">
          <AlertTriangle aria-hidden className="mt-0.5 h-4 w-4 shrink-0" />
          <p className="min-w-0 [overflow-wrap:anywhere]">{advice}</p>
        </div>
      )
    );
  });
}
