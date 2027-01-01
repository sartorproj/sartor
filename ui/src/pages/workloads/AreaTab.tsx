import { Component, createElement, lazy, Suspense, type ComponentType, type ReactNode } from 'react';
import type { WorkloadTab } from '@/areas/types';
import { Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import type { WorkloadRef } from '@/lib/paths';

const loaded = new WeakMap<WorkloadTab, ComponentType<{ workload: WorkloadRef }>>();

/** Made once for each tab: a component that is made again while it is shown would lose its state. */
function contentOf(tab: WorkloadTab) {
  const content = loaded.get(tab) ?? lazy(tab.load);
  loaded.set(tab, content);
  return content;
}

/** Keeps the page and its other tabs when one of another area breaks. */
class TabBoundary extends Component<{ label: string; children: ReactNode }, { error?: unknown }> {
  state: { error?: unknown } = {};

  static getDerivedStateFromError(error: unknown) {
    return { error: error ?? new Error('Unknown') };
  }

  render() {
    const { error } = this.state;
    if (!error) return this.props.children;
    return (
      <Panel flush>
        <State kind="away" title={`${this.props.label} can't be shown`} action={<Button onClick={() => window.location.reload()}>Reload</Button>}>
          If Sartor was just updated, loading the page again gets the new version.
        </State>
      </Panel>
    );
  }
}

/** A tab that another area adds. */
export function AreaTab({ tab, workload }: { tab: WorkloadTab; workload: WorkloadRef }) {
  return (
    <TabBoundary key={tab.path} label={tab.label}>
      <Suspense
        fallback={
          <Panel flush>
            <Loading what={tab.label} />
          </Panel>
        }
      >
        {createElement(contentOf(tab), { workload })}
      </Suspense>
    </TabBoundary>
  );
}
