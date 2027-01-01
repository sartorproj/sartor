import { describe, expect, test } from 'bun:test';
import type { ReactNode } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter, Route, Routes } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { AtelierSummary, Tailoring } from '@/lib/api';
import { gitOpsText, gitOpsTools, gitOpsView, gitProviderLabel, statusChangeLabel, summaryChangeLabel } from '@/lib/gitops';
import Atelier from '@/pages/settings/Settings';
import Workload from '@/pages/workloads/Workload';
import { AtelierForm } from './generator/AtelierForm';
import { WriteBackFields } from './generator/WriteBackFields';
import { EMPTY_ATELIER } from '@/lib/atelierYaml';
import { EMPTY_WRITE_BACK } from '@/lib/generatorYaml';
import { settingsOf, setTailoring, WORKLOAD_ROUTE } from '@/lib/v2/testFixtures';
import { DeployedBy, GitOpsCell } from './GitOps';

const html = (node: ReactNode) => renderToStaticMarkup(node);
const text = (node: ReactNode) => html(node).replace(/<[^>]+>/g, ' ').replace(/&#x27;/g, "'").replace(/\s+/g, ' ').trim();

const HELM_RELEASE = { tool: 'flux', kind: 'HelmRelease', namespace: 'apps', name: 'example-api' };
const APPLICATION = { tool: 'argocd', kind: 'Application', name: 'example-web' };
const NO_OWNER = { reason: 'NoOwner', message: 'No GitOps tool was found that deploys this workload.' };
const SUSPENDED = { reason: 'Suspended', message: 'The Flux HelmRelease apps/example-api is suspended. A merge has no effect until it is resumed.' };
const NOTE = 'The Flux HelmRelease apps/example-api could not be read: no permission.';

function page(node: ReactNode, data: Array<[unknown[], unknown]>) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  for (const [key, value] of data) client.setQueryData(key, value);
  return (
    <QueryClientProvider client={client}>
      <MemoryRouter>{node}</MemoryRouter>
    </QueryClientProvider>
  );
}

describe('gitOpsView', () => {
  test('without a list of owners it was not checked', () => {
    for (const raw of [undefined, null, 'x', 1, [], {}, { owners: null }, { owners: {} }, { warnings: [SUSPENDED] }]) {
      expect(gitOpsView(raw)).toBeUndefined();
    }
    expect(gitOpsTools(undefined)).toBe('Not checked');
  });

  test('no owners means checked and none found', () => {
    expect(gitOpsView({ owners: [] })).toEqual({ owners: [], warnings: [], note: undefined });
    expect(gitOpsTools(gitOpsView({ owners: [], warnings: [NO_OWNER] }))).toBe('None found');
    expect(gitOpsText(gitOpsView({ owners: [], warnings: [NO_OWNER] }))).toBe('None found');
  });

  test('shows tools, kinds and reasons of a newer server as sent, and drops what has no text', () => {
    const view = gitOpsView({
      owners: [{ tool: 'constructor', kind: 'Thing', name: 'a' }, null, { tool: 'flux', kind: 'Kustomization', name: 'b', suspended: 'yes', ready: null }],
      warnings: [{ reason: 'Newer', message: 'Text' }, { reason: 'toString' }, { message: 'Only text' }, {}, null],
      note: ' ',
    })!;
    expect(view.owners).toEqual([
      { tool: 'constructor', kind: 'Thing', name: 'a', suspended: undefined, ready: undefined },
      { tool: 'Unknown tool', kind: '', name: '(unnamed)', suspended: undefined, ready: undefined },
      { tool: 'Flux', kind: 'Kustomization', name: 'b', suspended: undefined, ready: undefined },
    ]);
    expect(view.warnings.map((w) => w.title)).toEqual(['Newer', 'toString', 'Warning']);
    expect(view.note).toBeUndefined();
  });

  test('several owners have one filter value, whatever their order', () => {
    const owners = [HELM_RELEASE, APPLICATION, { ...HELM_RELEASE, name: 'b' }];
    expect(gitOpsTools(gitOpsView({ owners }))).toBe('Argo CD and Flux');
    expect(gitOpsTools(gitOpsView({ owners: [...owners].reverse() }))).toBe('Argo CD and Flux');
  });
});

describe('the wording of a change', () => {
  const MR_URL = 'https://gitlab.example.com/group/subgroup/project/-/merge_requests/7';

  test.each([
    ['gitlab', { gitProvider: 'gitlab', prNumber: 7 }, 'MR !7'],
    ['github', { gitProvider: 'github', prNumber: 7 }, 'PR #7'],
    ['a provider the server does not know, by the URL', { prNumber: 7, prUrl: MR_URL }, 'MR !7'],
    ['an older server', { prNumber: 7, prUrl: 'https://github.com/example/platform/pull/7' }, 'PR #7'],
    ['the provider wins over the URL', { gitProvider: 'github', prNumber: 7, prUrl: MR_URL }, 'PR #7'],
    ['no number', { gitProvider: 'gitlab' }, 'MR'],
  ])('in the list: %s', (_, t, label) => {
    expect(summaryChangeLabel(t)).toBe(label);
  });

  const status = (s: Record<string, unknown>) => statusChangeLabel(s as unknown as Tailoring['status']);
  test('on the page, from the record with the same number and URL', () => {
    const url = 'https://git.example.com/a/b/7';
    const changes = [
      { prNumber: 7, prUrl: 'https://git.example.com/old/b/7', provider: 'github' },
      { prNumber: 7, prUrl: url.toUpperCase(), provider: 'gitlab' },
    ];
    expect(status({ prNumber: 7, prUrl: url, changes })).toBe('MR !7');
    expect(status({ prNumber: 8, prUrl: url, changes })).toBe('PR #8');
    expect(status({ prNumber: 7, prUrl: url, changes: [{ prNumber: 7, provider: 'gitlab' }] })).toBe('MR !7');
    expect(status({ prNumber: 7, prUrl: url, changes: 'x' })).toBe('PR #7');
    expect(status({ prNumber: 7, prUrl: MR_URL })).toBe('MR !7');
    expect(status({})).toBe('PR');
  });

  test('of the provider', () => {
    expect(['github', 'gitlab', 'GitLab', 'gitea', '', undefined].map(gitProviderLabel)).toEqual(['GitHub', 'GitLab', 'GitLab', 'gitea', undefined, undefined]);
  });
});

describe('GitOpsCell', () => {
  const cell = (raw: unknown) => <GitOpsCell view={gitOpsView(raw)} />;

  test('an owner that was not looked for is not one that was not found', () => {
    expect(text(cell(undefined))).toBe('Not checked');
    expect(text(cell({ owners: [], warnings: [NO_OWNER] }))).toBe('None found');
    expect(html(cell({ owners: [], warnings: [NO_OWNER] }))).toContain(`title="${NO_OWNER.message}"`);
  });

  test('warnings are readable with the mouse, the keyboard and screen readers', () => {
    const node = cell({ owners: [HELM_RELEASE], warnings: [SUSPENDED, { reason: 'Overridden', message: 'More' }] });
    expect(text(node)).toBe(`Flux apps/example-api Suspended +1 : ${SUSPENDED.message} More`);
    expect(html(node)).toContain('tabindex="0"');
  });

  test('escapes markup', () => {
    expect(html(cell({ owners: [{ ...HELM_RELEASE, name: '<img src=x>' }], warnings: [{ reason: 'A', message: '<img src=x>' }] }))).not.toContain('<img');
  });
});

describe('DeployedBy', () => {
  const block = (raw: unknown) => text(<DeployedBy view={gitOpsView(raw)} />);

  test('not checked, and none found', () => {
    expect(block(undefined)).toStartWith('Deployed by Not checked · Sartor looks for');
    expect(block({ owners: [], warnings: [NO_OWNER] })).toBe(`Deployed by None found No GitOps tool found : ${NO_OWNER.message}`);
  });

  test('the state of a resource only when it was read', () => {
    expect(block({ owners: [HELM_RELEASE] })).toBe('Deployed by Flux HelmRelease apps/example-api');
    expect(block({ owners: [{ ...HELM_RELEASE, suspended: false }] })).toBe('Deployed by Flux HelmRelease apps/example-api');
    expect(block({ owners: [{ ...HELM_RELEASE, suspended: false, ready: true }] })).toEndWith('apps/example-api Ready');
    expect(block({ owners: [{ ...HELM_RELEASE, suspended: true, ready: false }] })).toEndWith('apps/example-api Suspended Not ready');
    expect(block({ owners: [{ ...HELM_RELEASE, suspended: true, ready: true }] })).toEndWith('apps/example-api Suspended');
  });

  test('several owners, warnings and the note', () => {
    const t = block({ owners: [HELM_RELEASE, APPLICATION], warnings: [SUSPENDED], note: NOTE });
    expect(t).toBe(`Deployed by Flux HelmRelease apps/example-api Argo CD Application example-web Suspended : ${SUSPENDED.message} ${NOTE}`);
  });
});

describe('Workload page', () => {
  const detail = (status: Record<string, unknown>, tab = '') => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const path = setTailoring(client, {
      metadata: { name: 'example-api', namespace: 'apps' },
      spec: { target: { kind: 'Deployment', name: 'example-api' }, fitProfileRef: { name: 'balanced' }, paused: false },
      status,
    } as unknown as Tailoring);
    return text(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={[path + tab]}>
          <Routes>
            <Route path={WORKLOAD_ROUTE} element={<Workload />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    );
  };

  test('says "Not checked" before the first analysis', () => {
    expect(detail({}, '/settings')).toContain('Deployed by Not checked');
  });

  test('a merge request and its owner', () => {
    const status = { prNumber: 7, prState: 'open', prUrl: 'https://git.example.com/a/7', changes: [{ prNumber: 7, provider: 'gitlab', state: 'open' }], gitOps: { owners: [HELM_RELEASE], warnings: [SUSPENDED] } };
    const t = detail(status);
    expect(t).toContain('MR !7 open');
    expect(t).not.toContain('PR #7');
    expect(t).toContain('Deployed by Flux.');
    expect(t).toContain(SUSPENDED.message);
    expect(detail(status, '/settings')).toContain('Deployed by Flux HelmRelease apps/example-api');
  });
});

describe('Atelier', () => {
  const atelier = { gitProviderType: 'gitlab', gitProviderConnected: true, prometheusConnected: true, argoCDEnabled: false, argoCDConnected: false } as AtelierSummary;
  const show = (patch: Partial<AtelierSummary>) => text(page(<Atelier />, [[['v2', 'settings'], settingsOf({ ...atelier, ...patch })]]));

  test('the name of the provider', () => {
    expect(show({})).toMatch(/Git: GitLab.*accepts the token.*Works/);
    expect(show({ gitProviderType: 'github', gitProviderConnected: false })).toContain('Git: GitHub');
  });

  test('without a reason nobody looked, so nothing is said to be broken', () => {
    const t = show({ gitProviderConnected: false });
    expect(t).toMatch(/Nothing is known to be wrong\. GitLab was not checked/);
    expect(t).not.toMatch(/Failed|doesn't work/);
  });

  test('why Git is not connected', () => {
    const failed = 'Failed to connect to Git provider: the token is expired or revoked';
    for (const [gitProviderType, label] of [['github', 'GitHub'], ['gitlab', 'GitLab']]) {
      const out = show({ gitProviderType, gitProviderConnected: false, gitProviderReason: 'ConnectionFailed', gitProviderMessage: failed });
      for (const part of [`${label} doesn't work`, 'Failed', `Connection failed: ${failed}`, 'How to change it']) expect(out).toContain(part);
    }
    const disconnected = (gitProviderReason?: unknown, gitProviderMessage?: unknown) =>
      show({ gitProviderConnected: false, gitProviderReason, gitProviderMessage } as Partial<AtelierSummary>);
    expect(disconnected('SecretNamespaceNotAllowed', 'refused')).toContain('Secret in another namespace');
    for (const reason of ['SomethingNew', 'constructor']) expect(disconnected(reason, 'new')).toContain(reason);
    expect(disconnected('SomethingNew')).toContain('SomethingNew');
    expect(disconnected(undefined, 'only a message')).toMatch(/Not connected.*only a message/);
    expect(disconnected('ConnectionFailed', 'long '.repeat(5000))).toContain('long '.repeat(5000).trim());
  });

  test('a warning while Git is connected', () => {
    const connected = (gitProviderReason?: unknown, gitProviderMessage?: unknown) =>
      show({ gitProviderReason, gitProviderMessage } as Partial<AtelierSummary>);
    const out = connected('TokenExpiresSoon', 'the token expires on 2030-01-02');
    expect(out).toMatch(/Token expires soon: the token expires on 2030-01-02.*Look at it/);
    expect(out).not.toContain('Failed');
    expect(connected('SomethingNew', 'new')).toMatch(/SomethingNew: new/);
    expect(connected('Connected', 'all is well')).toBe(show({}));
    expect(connected(undefined, 'all is well')).toBe(show({}));
  });

  test('without a usable reason and message the page stays as on older servers', () => {
    for (const gitProviderConnected of [true, false]) {
      const before = show({ gitProviderConnected });
      for (const value of [null, '', '  ', 5, {}, ['x']] as unknown as string[]) {
        expect(show({ gitProviderConnected, gitProviderReason: value, gitProviderMessage: value })).toBe(before);
      }
    }
  });

  test('Flux only when Sartor may read it', () => {
    expect(show({ fluxEnabled: true })).toContain('Flux');
    for (const fluxEnabled of [false, undefined]) expect(show({ fluxEnabled })).not.toContain('Flux');
  });
});

describe('generator forms', () => {
  const writeBack = (patch: Partial<typeof EMPTY_WRITE_BACK>) => text(<WriteBackFields value={{ ...EMPTY_WRITE_BACK, ...patch }} onChange={() => {}} errors={{}} />);

  test('the fields of each write-back type', () => {
    expect(writeBack({})).not.toMatch(/Value Path|ConfigMap|HelmRelease Name/);
    expect(writeBack({ writeBackType: 'helm' })).toMatch(/Value Path \*.*From the top of the values file/);
    expect(writeBack({ writeBackType: 'flux-helmrelease' })).toMatch(/HelmRelease Name.*Values ConfigMap.*Starts below spec\.values/);
    expect(writeBack({ writeBackType: 'flux-helmrelease', valuesConfigMap: 'values' })).toContain('From the top of the values in the ConfigMap');
    expect(writeBack({ writeBackType: 'flux-kustomization', severalContainers: true })).toMatch(/Kustomization Name/);
    expect(writeBack({ writeBackType: 'flux-kustomization', severalContainers: true })).not.toMatch(/Value Path|ConfigMap/);
    expect(writeBack({ writeBackType: 'helm', severalContainers: true })).toContain('Add container');
  });

  test('where the autoscaler is, with a path in the values only for Helm', () => {
    expect(writeBack({})).toContain('File of the Autoscaler');
    expect(writeBack({})).not.toContain('Value Path of the Autoscaler');
    expect(writeBack({ writeBackType: 'helm' })).toContain('Value Path of the Autoscaler');
  });

  test('the address of GitLab', () => {
    expect(text(<AtelierForm value={EMPTY_ATELIER} onChange={() => {}} />)).not.toContain('GitLab URL');
    expect(text(<AtelierForm value={{ ...EMPTY_ATELIER, gitProvider: 'gitlab' }} onChange={() => {}} />)).toContain('GitLab URL');
  });
});
