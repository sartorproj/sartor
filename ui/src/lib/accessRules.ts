import { placeText } from './access';
import { covers } from './names';
import { POLICY_NAME, type Difference } from './policies';
import { providerName, usesScim } from './session';
import { splitNames } from './sizing';
import { DASH } from './format';
import type { Schemas } from './v2/client';

export type AccessRule = Schemas['AccessRule'];
export type AccessRuleInput = Schemas['AccessRuleInput'];
export type ApiKey = Schemas['ApiKey'];
type Subject = Schemas['AccessSubject'];
type Role = Schemas['AccessRole'];

const ROLES: Record<Role, { does: string; may: string }> = {
  viewer: { does: 'reads', may: 'read' },
  operator: { does: 'also changes how workloads are sized, writes to Git and reads logs', may: 'change how workloads are sized, write to Git and read logs' },
  approver: { does: 'also reads logs and decides about changes that wait for an approval', may: 'read logs and decide about changes that wait for an approval' },
  admin: { does: 'does everything, also policies, clusters and access rules', may: 'do everything' },
};

/** What a rule can give. An API key can never approve. */
export const roleOptions = (subjectType: string) =>
  (Object.keys(ROLES) as Role[]).filter((role) => role !== 'approver' || subjectType !== 'apiKey').map((role) => ({ value: role, label: `${role}: ${ROLES[role].does}` }));

type AnySubject = { type: string; id?: string; name?: string; provider?: string };

const SUBJECTS: Record<string, string> = { apiKey: 'API key', person: 'person', group: 'group', scimGroup: 'group' };

const isGroup = (type: string | undefined): boolean => type === 'group' || type === 'scimGroup';

export function subjectText({ type, id, name, provider }: AnySubject): string {
  const text = `${Object.hasOwn(SUBJECTS, type) ? SUBJECTS[type] : type} ${name || id || ''}`.trim();
  return isGroup(type) && provider ? `${text} of ${provider}` : text;
}

/** The start of a sentence about a subject, up to "may". */
const whoText = (s: AnySubject): string => (s.type === 'person' ? s.name || `The person ${s.id}` : isGroup(s.type) ? `Everybody in the ${subjectText(s)}` : `The ${subjectText(s)}`);

/** Groups of two identity providers can have the same id. */
export const isSame = (a: AnySubject | undefined, b: AnySubject | undefined): boolean =>
  !!a?.id && a.type === b?.type && a.id === b.id && (!isGroup(a.type) || a.provider === b.provider);

/** Whether a rule for `subject` is about the caller, also through a group. */
export const isAbout = (subject: AnySubject | undefined, caller: Schemas['Caller'] | undefined): boolean =>
  subject && isGroup(subject.type) ? !!subject.id && !!subject.provider && subject.provider === caller?.subject?.provider && !!caller.groups?.includes(subject.id) : isSame(subject, caller?.subject);

/** Whether a rule is for a group that no longer counts, because its provider now sends the groups by itself. */
export const isReplaced = (subject: AnySubject, providers: Schemas['IdentityProvider'][] | undefined): boolean => subject.type === 'group' && usesScim(providers, subject.provider);

/** Two people can have the same name and email, above all at different providers, so what tells them apart is there too. */
export function personLabels(people: Pick<Schemas['User'], 'id' | 'name' | 'email' | 'userName' | 'provider'>[], providers: Schemas['IdentityProvider'][]): string[] {
  const several = providers.length > 1 || people.some((u) => u.provider !== providers[0]?.id);
  const labels = people.map((u) => [u.name, u.email ?? u.userName, several && providerName(providers, u.provider)].filter(Boolean).join(', '));
  return labels.map((label, i) => (labels.some((other, j) => j !== i && other === label) ? `${label}, ${people[i].id}` : label));
}

export interface AccessRuleDraft {
  name: string;
  description: string;
  subject: Subject;
  /** What the subject is called, for the sentence about the rule. */
  subjectName?: string;
  role: Role | '';
  clusters: string;
  namespaces: string;
}

const subjectInput = ({ type, id, provider }: Subject): Subject => ({ type, id: id.trim(), ...(provider && { provider }) });

export const ruleDraft = (rule?: AccessRule): AccessRuleDraft => ({
  name: rule?.name ?? '',
  description: rule?.description ?? '',
  subject: rule ? subjectInput(rule.subject) : { type: 'apiKey', id: '' },
  subjectName: rule?.subject.name,
  role: rule?.role ?? '',
  clusters: rule?.clusters?.join(', ') ?? '',
  namespaces: rule?.namespaces?.join(', ') ?? '',
});

const MAX_NAMES = 100;
const some = (names: string[]) => (names.length > 0 ? names : undefined);

export type RuleErrors = Partial<Record<keyof AccessRuleDraft, string>>;

/** What the form would send, and what is wrong with it. */
export function parseRule(draft: AccessRuleDraft): { input: AccessRuleInput; errors: RuleErrors } {
  const everywhere = draft.role === 'admin';
  const clusters = everywhere ? [] : splitNames(draft.clusters);
  const namespaces = everywhere ? [] : splitNames(draft.namespaces);
  const errors: RuleErrors = {};
  if (!POLICY_NAME.test(draft.name.trim())) errors.name = 'Up to 63 lower case letters, digits and dashes';
  if (draft.description.trim().length > 1000) errors.description = 'At most 1000 characters';
  if (!draft.subject.id.trim()) errors.subject = draft.subject.type === 'group' ? 'Name the group' : 'Choose who gets the role';
  else if (draft.subject.type === 'group' && !draft.subject.provider) errors.subject = 'Choose the identity provider of the group';
  if (!draft.role) errors.role = 'Choose a role';
  if (!everywhere && draft.clusters.trim() && clusters.length === 0) errors.clusters = 'Name a cluster, or leave this empty for all';
  else if (clusters.length > MAX_NAMES) errors.clusters = `At most ${MAX_NAMES} names`;
  if (!everywhere && draft.namespaces.trim() && namespaces.length === 0) errors.namespaces = 'Name a namespace, or leave this empty for all';
  else if (namespaces.length > MAX_NAMES) errors.namespaces = `At most ${MAX_NAMES} names`;
  return {
    input: {
      description: draft.description.trim() || undefined,
      subject: subjectInput(draft.subject),
      role: draft.role || 'viewer',
      clusters: some(clusters),
      namespaces: some(namespaces),
    },
    errors,
  };
}

/** "The API key ci may read in all clusters." */
export const ruleSentence = ({ subject, role, clusters, namespaces }: Pick<AccessRuleInput, 'subject' | 'role' | 'clusters' | 'namespaces'>): string =>
  `${whoText(subject)} may ${Object.hasOwn(ROLES, role) ? ROLES[role].may : `do what the role ${role} allows`} in ${placeText({ clusters, namespaces })}.`;

/** The names among those of a rule that stand for no cluster that is known. */
export const unknownClusters = (text: string, clusters: string[]): string[] => splitNames(text).filter((name) => !clusters.some((c) => covers(name, c)));

const FIELDS: Array<[name: string, label: string, text: (r: AccessRule) => string]> = [
  ['subject', 'Who', (r) => subjectText(r.subject)],
  ['role', 'Role', (r) => r.role],
  ['where', 'Where', placeText],
  ['description', 'Description', (r) => r.description ?? DASH],
];

export const ruleDifferences = (before: AccessRule, after: AccessRule): Difference[] =>
  FIELDS.map(([name, label, text]) => ({ name, label, before: text(before), after: text(after) })).filter((d) => d.before !== d.after);
