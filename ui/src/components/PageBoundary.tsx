import { Component, type ReactNode } from 'react';
import { Page } from './Page';
import { State } from './State';
import { Button } from './ui/button';

interface Props {
  /** The address. Another one gets a new try. */
  at: string;
  children: ReactNode;
}

/** Keeps the navigation when a page can't be loaded or breaks. */
export class PageBoundary extends Component<Props, { error?: unknown }> {
  state: { error?: unknown } = {};

  static getDerivedStateFromError(error: unknown) {
    return { error: error ?? new Error('Unknown') };
  }

  componentDidUpdate(before: Props) {
    if (this.state.error && before.at !== this.props.at) this.setState({ error: undefined });
  }

  render() {
    const { error } = this.state;
    if (!error) return this.props.children;
    return (
      <Page title="This page can't be shown">
        <State kind="away" title="Something went wrong in the UI" action={<Button onClick={() => window.location.reload()}>Reload</Button>}>
          <p>If Sartor was just updated, loading the page again gets the new version.</p>
          <p className="mt-1 font-mono text-13">{error instanceof Error ? error.message : String(error)}</p>
        </State>
      </Page>
    );
  }
}
