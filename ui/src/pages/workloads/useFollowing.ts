import { keepsPolicies, mayWritePolicies } from '@/lib/access';
import { useServer } from '@/lib/server';

/** How this server lets Sartor follow workloads: with a policy, or without a database or API keys with a Tailoring. */
export function useFollowing() {
  const { info } = useServer();
  // Without API keys nobody can write a policy, but everyone who may use kubectl can apply a Tailoring.
  if (!keepsPolicies(info) || info?.caller.authenticated === false) return { by: 'Tailoring' as const, to: '/generator', label: 'Write a Tailoring' };
  return { by: 'policy' as const, to: mayWritePolicies(info) ? '/new-policy' : undefined, label: 'Choose workloads' };
}
