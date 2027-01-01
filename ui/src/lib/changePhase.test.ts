import { describe, expect, test } from 'bun:test';
import { actorText } from './changePhase';

describe('actorText', () => {
  test('says API key once', () => {
    expect(actorText({ kind: 'apiKey', name: 'ci' })).toBe('API key ci');
    expect(actorText({ kind: 'apiKey', name: 'API key of the Secret' })).toBe('API key of the Secret');
    expect(actorText({ kind: 'apiKey', name: 'api-keys-example' })).toBe('API key api-keys-example');
  });
});
