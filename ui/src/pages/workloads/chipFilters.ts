import type { FollowedRow, Place } from './followedRows';
import type { WorkloadStateId } from '@/lib/workloadState';

export type WorkloadChipId = 'all' | 'memory' | 'short' | 'tooLarge' | 'rightSize' | 'notFollowed' | 'noRecommendation';

export const WORKLOAD_CHIPS: { id: WorkloadChipId; label: string; param: string }[] = [
  { id: 'all', label: 'All', param: '' },
  { id: 'memory', label: 'Out of memory', param: 'memory' },
  { id: 'short', label: 'Too small', param: 'short' },
  { id: 'tooLarge', label: 'Too large', param: 'too-large' },
  { id: 'rightSize', label: 'Right size', param: 'right-size' },
  { id: 'notFollowed', label: 'Not followed', param: 'not-followed' },
  { id: 'noRecommendation', label: 'No recommendation', param: 'no-recommendation' },
];

export function chipFromParam(value: string | null | undefined): WorkloadChipId {
  return WORKLOAD_CHIPS.find((c) => c.param === (value ?? ''))?.id ?? 'all';
}

export function paramFromChip(id: WorkloadChipId): string {
  return WORKLOAD_CHIPS.find((c) => c.id === id)?.param ?? '';
}

function saves(row: FollowedRow): boolean {
  return (row.perMonth ?? 0) > 0.005;
}

export function rowMatchesChip(row: FollowedRow, chip: WorkloadChipId): boolean {
  if (chip === 'all') return true;
  if (chip === 'notFollowed') return false;
  const { state } = row;
  switch (chip) {
    case 'memory':
      return state.id === 'memory';
    case 'short':
      return state.id === 'short';
    case 'tooLarge':
      return state.id === 'fine' && saves(row);
    case 'rightSize':
      return state.id === 'fine' && !saves(row);
    case 'noRecommendation':
      return (['gone', 'failing', 'notReady', 'noPods', 'waiting'] as WorkloadStateId[]).includes(state.id);
    default:
      return true;
  }
}

export function rowFromPlace(place: Place): FollowedRow {
  const savings = place.workload.savings;
  return {
    key: place.key,
    places: [place],
    state: place.state,
    inState: 1,
    cpu: undefined,
    memory: undefined,
    perMonth: savings.included ? savings.cost?.netPerMonth : undefined,
  };
}