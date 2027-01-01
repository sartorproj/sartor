import { describe, expect, test } from 'bun:test';
import { API_BASE } from './v2/client';
import { identityOf, loginUrl, logoutTarget, needsSignIn, needsAdmin, providerAdvice, providerProblem, safeReturn, signInError, signInPath } from './session';

describe('the address to return to', () => {
  test('keeps pages of this UI', () => {
    for (const path of ['/', '/changes?phase=approval&cluster=a', '/clusters/a/namespaces/b/workloads/Deployment/c', '/audit?object=%2F%2Fexample.com', '/changes/a%2Fb', '/apiary', '/?next=//example.com']) expect(safeReturn(path)).toBe(path);
  });

  test('never leads to another site', () => {
    const hostile = ['//example.com', '///example.com', '/\\example.com', '\\\\example.com', '/\t/example.com', '/\n/example.com', '\t//example.com', ' //example.com', '/.//example.com', '/a/..//example.com', '/%2e%2e//example.com', 'https://example.com', 'https:example.com', 'javascript:alert(1)', 'data:text/html,x', 'example.com', '@example.com', '?x', '', null, undefined];
    for (const text of hostile) expect(safeReturn(text)).toBe('/');
  });

  test('is no loop, no answer of the API and not too long', () => {
    for (const text of ['/sign-in', '/sign-in/', '/sign-in//?a=b', '/sign-in?return=/a', '/a/../sign-in', '/api/v2/auth/logout', '/api', `/${'a'.repeat(2000)}`]) expect(safeReturn(text)).toBe('/');
    expect(safeReturn(`/${'a'.repeat(1999)}`)).toHaveLength(2000);
  });

  test('goes along to the page for signing in and to the identity provider', () => {
    expect(signInPath({ pathname: '/', search: '' })).toBe('/sign-in');
    expect(signInPath({ pathname: '/changes', search: '?phase=open' })).toBe('/sign-in?return=%2Fchanges%3Fphase%3Dopen');
    expect(loginUrl('a/b', '/changes?x=1&y=2')).toBe(`${API_BASE}/auth/login/a%2Fb?return=%2Fchanges%3Fx%3D1%26y%3D2`);
    expect(loginUrl('a', '//example.com')).toBe(`${API_BASE}/auth/login/a?return=%2F`);
  });
});

test('signing out only goes on to a web address', () => {
  expect(logoutTarget('https://id.example.com/logout?x=1')).toBe('https://id.example.com/logout?x=1');
  for (const text of [undefined, '', 'javascript:alert(1)', 'data:text/html,x', '/x', '//example.com']) expect(logoutTarget(text)).toBe('/sign-in');
});

test('why signing in failed, without text from the address', () => {
  const providers = [{ id: 'main', name: 'Example ID', type: 'oidc', scim: false }];
  expect(signInError(null, 'main', providers)).toBeUndefined();
  expect(signInError('denied', 'main', providers)).toStartWith('Example ID refused');
  expect(signInError('not_provisioned', 'main', providers)).toStartWith("Example ID hasn't given you access");
  expect(signInError('expired', null, providers)).toContain('10 minutes');
  expect(signInError('busy', 'main', providers)).toBe('The server is busy. Try again.');
  for (const code of ['<b>x</b>', 'constructor', 'failed']) {
    const text = signInError(code, 'call 555-0100', providers)!;
    expect(text).toStartWith('Signing in failed');
    expect(text).not.toContain('555');
  }
});

test('a provider that nobody can sign in with', () => {
  const provider = { id: 'main', name: 'Example ID', type: 'oidc', scim: false };
  expect(providerProblem(provider)).toBeUndefined();
  expect(providerProblem({ ...provider, problem: 'metadata_expired' })).toMatch(/Example ID.*has expired.*administrator.*saml\.metadataFile/);
  const unknown = providerProblem({ ...provider, problem: 'constructor' })!;
  expect(unknown).toMatch(/Example ID.*log of the server/);
  expect(unknown).not.toContain('constructor');

  for (const [problem, what] of [['certificate_expired', 'has expired'], ['certificate_expiring', 'expires within 30 days']]) {
    expect(providerProblem({ ...provider, problem })).toBeUndefined();
    expect(providerAdvice({ ...provider, problem })).toMatch(new RegExp(`certificate of Example ID ${what}.*still works.*replace the metadata file`));
    expect(signInError(problem, 'main', [{ ...provider, problem }])).toStartWith('Signing in with Example ID failed');
  }
  expect(providerAdvice(provider)).toBeUndefined();
  expect([undefined, 'certificate_expiring', 'certificate_expired', 'metadata_expired', 'something_new'].map((problem) => needsAdmin({ ...provider, problem }))).toEqual([false, false, true, true, true]);
  expect(providerAdvice({ ...provider, problem: 'metadata_expired' })).toStartWith('Nobody can sign in');

  expect(signInError('metadata_expired', 'main', [provider])).toMatch(/^Signing in with Example ID failed.*administrator/);
  expect(signInError('metadata_expired', null, [provider])).toStartWith('Signing in failed');
  expect(signInError('metadata_expired', 'main', [{ ...provider, problem: 'metadata_expired' }])).toBeUndefined();
});

test('who is signed in', () => {
  const person = (id: string) => ({ role: 'viewer', grants: [], authenticated: true, credential: 'session', subject: { type: 'person', id, name: 'Same' } });
  expect(identityOf(person('a'))).not.toBe(identityOf(person('b')));
  expect(identityOf(undefined)).toBeUndefined();
  const signIn = { enabled: true, providers: [], recovery: false };
  expect(needsSignIn({ signIn })).toBe(true);
  expect(needsSignIn({ signIn, caller: person('a') })).toBe(false);
  expect(needsSignIn({ signIn: { ...signIn, enabled: false } })).toBe(false);
  expect(needsSignIn(undefined)).toBe(false);
});
