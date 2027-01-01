import { useQueryClient } from '@tanstack/react-query';

/** What other pages know about rights is out of date after a rule changed. */
export function useRulesChanged() {
  const client = useQueryClient();
  return () => {
    for (const key of ['access-rules', 'server-info', 'audit-events']) client.invalidateQueries({ queryKey: ['v2', key] });
  };
}
