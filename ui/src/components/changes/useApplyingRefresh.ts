import { useQueryClient } from '@tanstack/react-query';

const LISTS = ['change', 'changes', 'changes-all', 'changes-recent', 'changes-waiting', 'effective-settings'];

/** Reads everything again that an undo, a pause or a stop can change. */
export function useApplyingRefresh() {
  const client = useQueryClient();
  return (cluster: string) =>
    Promise.all([
      ...[...LISTS.map((key) => ['v2', key]), ['v2', 'applying', cluster], ['v2', 'nav-count', 'changes'], ['attention']].map((queryKey) => client.invalidateQueries({ queryKey })),
    ]);
}
