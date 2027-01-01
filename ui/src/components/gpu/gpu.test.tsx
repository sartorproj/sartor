import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { normalizeDiscoveryReport, type Tailoring } from '@/lib/api';
import { DISCOVERY_REPORT_RESPONSE, GPU_REPORT, GPU_REPORT_PARTIAL, GPU_REPORT_WITHOUT_PRICES } from '@/lib/serverContract.fixtures';
import { NotFollowedList } from '@/pages/workloads/NotFollowed';
import { discovered } from '@/pages/workloads/useDiscovered';
import { GPUCard } from './TailoringGPUs';

const report = (gpu?: object, changes: object = {}) => normalizeDiscoveryReport({ ...DISCOVERY_REPORT_RESPONSE.data, cluster: 'east', ...changes, gpu });
const plain = (markup: string) => markup.replace(/<[^>]+>/g, ' ').replace(/&#x27;/g, "'").replace(/\s+/g, ' ');
const render = (node: React.ReactNode) =>
  renderToStaticMarkup(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>{node}</MemoryRouter>
    </QueryClientProvider>,
  );
const { data } = DISCOVERY_REPORT_RESPONSE;
const page = (gpu?: object) =>
  render(
    <NotFollowedList
      data={discovered(
        [
          {
            cluster: 'east',
            state: 'ready',
            generatedAt: data.generatedAt,
            window: data.window,
            comparisonWindow: data.comparisonWindow,
            metricsSource: data.metricsSource,
            totals: data.totals,
            pricing: data.pricing,
            gpu: gpu as { [key: string]: unknown } | undefined,
          },
        ],
        data.workloads.map((w) => ({
          cluster: 'east',
          group: 'apps',
          namespace: w.namespace,
          kind: w.kind,
          name: w.name,
          replicas: w.replicas,
          containers: w.containers,
          provisioning: w.provisioning,
          protected: w.protected,
          notes: w.notes,
          savings: { cpuCores: w.cpuCores, memoryGiB: w.memoryGiB, requestedCpuCores: w.requestedCpuCores, requestedMemoryGiB: w.requestedMemoryGiB, cost: w.cost },
        })),
        [],
        [],
      )}
      now={new Date('2026-12-29T02:08:14Z')}
    />,
  );
const rowText = (markup: string, name: string) => plain(markup.split('<tr').find((tr) => tr.includes(`>${name}<`)) ?? '');

describe('Discovery', () => {
  test('has no GPU parts without GPUs or with an older server', () => {
    expect(plain(page())).not.toContain('GPU');
  });

  test('shows amounts apart from GPU hours and low confidence', () => {
    const t = plain(page(GPU_REPORT));
    expect(t).toMatch(/GPU savings \$5,507 \/ month once 2 nodes are removed and 1 node is replaced by a smaller type/);
    expect(t).toMatch(/Efficiency gain 730 GPU hours \/ month free on nodes that stay; this doesn't lower the bill/);
    expect(t).toMatch(/Low confidence \$988 \/ month more, not counted/);
    expect(t).toContain("so don't add them to the net savings above");
    // The CPU and memory savings stay as they are.
    expect(t).toMatch(/Net savings a month .* \$49 /);
  });

  test('names the clusters', () => {
    const markup = page(GPU_REPORT);
    expect(plain(markup)).toContain('Of all 3 clusters in the metrics. CPU and memory on this page are only those of east.');
    expect(rowText(markup, 'demo')).toContain('west');
    expect(plain(page(GPU_REPORT_PARTIAL))).not.toMatch(/Cluster All|clusters in the metrics/);
  });

  test('partial metrics are unknown, not none', () => {
    const markup = page(GPU_REPORT_PARTIAL);
    expect(plain(markup)).toMatch(/GPU savings Unknown/);
    expect(plain(markup)).toMatch(/Efficiency gain Unknown/);
    expect(rowText(markup, 'detector')).toMatch(/number per pod unknown .* unknown unknown/);
    expect(markup).not.toContain('id="gpu-nodes"');
  });

  test('without prices there are no amounts', () => {
    const markup = page(GPU_REPORT_WITHOUT_PRICES);
    const gpuPart = plain(markup.slice(markup.indexOf('id="discovery-gpus"'), markup.indexOf('id="gpu-nodes"')));
    expect(gpuPart).toMatch(/GPU savings No price 2 nodes without a price can be removed/);
    expect(gpuPart).toContain('4,380 GPU hours');
    expect(gpuPart).not.toContain('$');
    expect(rowText(markup, 'old-model')).toContain('no price');
    expect(plain(markup)).not.toContain('no cheaper machine was found');
  });

  test('an empty workload list leaves only the warnings', () => {
    const markup = page({ ...GPU_REPORT_PARTIAL, workloads: [] });
    expect(plain(markup)).toContain('kube-state-metrics has no node or pod data');
    expect(markup).not.toContain('id="gpu-workloads"');
    expect(plain(markup)).not.toContain('GPU savings');
  });

  test('offers nothing to apply', () => {
    const markup = page(GPU_REPORT);
    expect(markup).not.toMatch(/<button[^>]*>[^<]*(apply|create|merge)/i);
  });
});

describe('GPUCard', () => {
  const tailoring = (target: object) => ({ metadata: { name: 't', namespace: 'ml' }, spec: { target } }) as unknown as Tailoring;
  const card = (target: object, gpu?: object) => render(<GPUCard report={report(gpu)} tailoring={tailoring(target)} />);
  const embedder = { kind: 'Deployment', name: 'embedder' };

  test('shows the GPUs of the workload and what its amount needs', () => {
    const t = plain(card(embedder, GPU_REPORT));
    expect(t).toMatch(/GPUs per pod 4 A10G/);
    expect(t).toContain('Medium confidence 79');
    expect(t).toContain('$3,634 per month once node gpu-2 is replaced by 1 × g5.2xlarge.');
    expect(t).toContain("it doesn't change GPU requests, and pull requests don't contain them");
  });

  test('is left out without GPUs, for another workload and before the report is there', () => {
    expect(card(embedder)).toBe('');
    expect(card({ kind: 'Deployment', name: 'example-api' }, GPU_REPORT)).toBe('');
    expect(render(<GPUCard tailoring={tailoring(embedder)} />)).toBe('');
  });

  test('says no price or unknown instead of an amount', () => {
    expect(plain(card(embedder, GPU_REPORT_WITHOUT_PRICES))).toMatch(/Saved \/ month no price 2,190 GPU hours become free/);
    const detector = { kind: 'Deployment', name: 'detector', namespace: 'vision' };
    expect(plain(render(<GPUCard report={report(GPU_REPORT_PARTIAL, { cluster: '' })} tailoring={tailoring(detector)} />))).toMatch(/Saved \/ month unknown/);
  });
});
