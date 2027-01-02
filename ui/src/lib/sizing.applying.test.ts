import { describe, expect, test } from 'bun:test';
import { withApplyWith } from './sizing';

describe('withApplyWith', () => {
  test('only the agent applies changes without an approval', () => {
    expect(withApplyWith({ applyWith: 'agent', applyAutomatically: 'true' }, 'pullRequest')).toEqual({ applyWith: 'pullRequest', applyAutomatically: '' });
    expect(withApplyWith({ applyWith: 'agent', applyAutomatically: 'true' }, '')).toEqual({ applyWith: '', applyAutomatically: '' });
    expect(withApplyWith({ applyWith: '', applyAutomatically: 'true' }, 'agent')).toEqual({ applyWith: 'agent', applyAutomatically: 'true' });
  });
  test('that somebody has to approve them stays', () => {
    expect(withApplyWith({ applyWith: 'agent', applyAutomatically: 'false' }, '')).toEqual({ applyWith: '', applyAutomatically: 'false' });
  });
});
