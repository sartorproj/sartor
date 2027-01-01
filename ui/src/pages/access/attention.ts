import type { AttentionItem, AttentionSource } from '@/areas/types';
import { keepsAccess, mayManageAccess } from '@/lib/access';
import { needsAdmin, providerAdvice, providerProblem } from '@/lib/session';
import { apiV2 } from '@/lib/v2/api';

const action = { label: 'Show the groups', to: '/groups' };

/**
 * What is wrong with the groups of identity providers. Only for those who can do something about it: whoever
 * has no rights because of it reads that instead of every page.
 */
export const groupAttention: AttentionSource = {
  id: 'groups',
  what: 'the groups of the identity provider',
  shown: ({ info, signIn }) => mayManageAccess(info) && keepsAccess(info) && !!signIn?.providers.some((p) => p.scim),
  load: async () => {
    const [{ problems = [] }, providers] = await Promise.all([apiV2.getServerInfo(), apiV2.listScimProviders()]);
    const noAdmins = problems.filter((p) => p.code === 'adminGroupMissing');
    return [
      ...noAdmins.map((p, i): AttentionItem => ({ id: `admins-${i}`, title: 'Nobody is admin through the admin group', text: p.message, tone: 'bad', action })),
      ...providers.items
        .filter((p) => p.syncNeededSince)
        .map(
          (p): AttentionItem => ({
            id: `sync-${p.id}`,
            title: `${p.name} has to send everything again`,
            text: `The database was restored from a backup, and nobody is in a group of ${p.name} since. Start a full sync there.`,
            tone: 'bad',
            since: Date.parse(p.syncNeededSince!),
            action,
          }),
        ),
    ];
  },
};

/** Identity providers that nobody can sign in with, or whose certificate has expired. One that expires soon can wait. */
export const providerAttention: AttentionSource = {
  id: 'identity-providers',
  what: 'the identity providers',
  shown: ({ info, signIn }) => mayManageAccess(info) && keepsAccess(info) && !!signIn?.providers.some(needsAdmin),
  load: async () =>
    (await apiV2.getSession()).signIn.providers.filter(needsAdmin).map(
      (p): AttentionItem => ({
        id: p.id,
        title: providerProblem(p) ? `Nobody can sign in with ${p.name}` : `The certificate of ${p.name} has expired`,
        text: providerAdvice(p)!,
        tone: providerProblem(p) ? 'bad' : 'warn',
        action: { label: 'Show the access rules', to: '/access' },
      }),
    ),
};
