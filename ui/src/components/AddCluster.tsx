import { ApiCalls } from './ApiCall';
import { CodeBlock } from './CopyButton';

/** How clusters are added where this UI may not do it. */
export function AddCluster() {
  return (
    <>
      <ApiCalls
        title="Add a cluster with the API"
        role="admin"
        calls={[
          { title: 'Adds the cluster. The answer has the token and the commands for the agent, and is shown only once:', request: { method: 'POST', path: '/clusters', body: { name: 'NAME' } } },
          { title: 'Gets another token when the first one has expired:', request: { method: 'POST', path: '/clusters/NAME/bootstrap-tokens', body: { tokenMinutes: 60 } } },
        ]}
      />
      <details className="rounded-lg border border-border bg-panel px-4 py-3 text-muted-foreground">
        <summary className="cursor-pointer select-none font-medium hover:text-foreground">Add a cluster on the command line</summary>
        <p className="mb-2 mt-2">Run these where the Sartor server runs, with its database URL set. The second one prints a token for the agent.</p>
        <CodeBlock text={'server clusters create NAME\nserver clusters token NAME'} what="the commands of the server" />
      </details>
    </>
  );
}
