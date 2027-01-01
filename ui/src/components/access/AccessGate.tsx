import type { ReactNode } from 'react';
import { Panel } from '@/components/Page';
import { State } from '@/components/State';
import { isPerson, keepsAccess, keepsAudit, knowsGrants, mayManageAccess, mayReadAudit } from '@/lib/access';
import { useServer } from '@/lib/server';

const PAGES = {
  access: { what: 'the access rules', keeps: keepsAccess, may: mayManageAccess, needs: 'the role admin for all clusters' },
  people: { what: 'the people', keeps: keepsAccess, may: mayManageAccess, needs: 'the role admin for all clusters' },
  groups: { what: 'the groups', keeps: keepsAccess, may: mayManageAccess, needs: 'the role admin for all clusters' },
  audit: { what: 'the audit log', keeps: keepsAudit, may: mayReadAudit, needs: 'the role admin' },
};

/** Shows the page to those who may see it, and says why it isn't there to the others. */
export function AccessGate({ page, children }: { page: keyof typeof PAGES; children: ReactNode }) {
  const { info } = useServer();
  const { what, keeps, may, needs } = PAGES[page];
  if (!info) return null;
  if (!knowsGrants(info)) {
    return (
      <Panel flush>
        <State kind="outdated" title={`This server doesn't have ${what}`}>
          Update the Sartor server to a release that supports {what}.
        </State>
      </Panel>
    );
  }
  if (!keeps(info)) {
    return (
      <Panel flush>
        <State kind="off" title={`This server keeps no ${what.replace(/^the /, '')}`}>
          Connect the server to a database to use {what}.
        </State>
      </Panel>
    );
  }
  if (may(info)) return children;
  return (
    <Panel flush>
      <State kind="forbidden" title={`You may not see ${what}`}>
        {info.caller.authenticated
          ? `That needs ${needs}. ${isPerson(info) ? 'Your access rules give you less.' : 'This UI, or its API key, has less.'}`
          : `That needs an API key with ${needs}, and this server has no API keys yet. "server keys create" makes one.`}
      </State>
    </Panel>
  );
}
