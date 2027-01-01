import { UserCog } from 'lucide-react';
import type { Area } from '@/areas/types';
import { keepsAccess, keepsAudit, mayManageAccess, mayReadAudit } from '@/lib/access';
import type { ServerState } from '@/lib/server';
import { groupAttention, providerAttention } from './attention';

const seesRules = ({ info }: ServerState) => mayManageAccess(info) && keepsAccess(info);
const seesPeople = (server: ServerState) => seesRules(server) && !!server.signIn;
const seesGroups = (server: ServerState) => seesRules(server) && !!server.signIn?.providers.some((p) => p.scim);
const seesAudit = ({ info }: ServerState) => mayReadAudit(info) && keepsAudit(info);

export const access: Area = {
  id: 'access',
  nav: {
    group: 'setup',
    label: 'Access',
    icon: UserCog,
    to: '/access',
    words: ['access rules', 'audit', 'audit log', 'people', 'groups', 'scim', 'roles', 'permissions'],
    tabs: [
      { to: '/access', label: 'Access rules', words: ['roles', 'permissions'], shown: seesRules },
      { to: '/people', label: 'People', words: ['users', 'sessions'], shown: seesPeople },
      { to: '/groups', label: 'Groups', words: ['scim', 'providers'], shown: seesGroups },
      { to: '/audit', label: 'Audit log', words: ['events', 'history'], shown: seesAudit },
    ],
  },
  shown: (server) => seesRules(server) || seesAudit(server),
  routes: {
    '/access': () => import('./AccessRules'),
    '/new-access-rule': () => import('./AccessRuleEdit').then((m) => ({ default: m.NewAccessRule })),
    '/access/:rule': () => import('./AccessRuleEdit').then((m) => ({ default: m.AccessRulePage })),
    '/people': () => import('./People'),
    '/groups': () => import('./Groups'),
    '/personal-tokens': () => import('./PersonalTokens'),
    '/audit': () => import('./AuditLog'),
  },
  attention: [groupAttention, providerAttention],
};
