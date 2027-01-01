import { asList, asRecord, nonEmptyString, type AtelierSummary, type Tailoring, type TailoringSummary } from './api';
import { changeRequestLabel } from './fleet';
import { isFiniteNumber } from './format';

export interface GitOpsOwnerView {
  /** "Flux" or "Argo CD"; other tools as sent. */
  tool: string;
  kind: string;
  /** "apps/api", or only the name when the namespace is not known. */
  name: string;
  /** Undefined when Sartor did not read the resource, which needs Flux read access. */
  suspended?: boolean;
  ready?: boolean;
}

export interface GitOpsWarningView {
  reason: string;
  title: string;
  message?: string;
}

export interface GitOpsView {
  /** Empty when Sartor looked and found none. */
  owners: GitOpsOwnerView[];
  /** Why a merge may not reach the workload. */
  warnings: GitOpsWarningView[];
  /** What Sartor could not read. */
  note?: string;
}

const TOOLS: Record<string, string> = { flux: 'Flux', argocd: 'Argo CD' };

export const NO_OWNER = 'NoOwner';

const WARNING_TITLES: Record<string, string> = {
  [NO_OWNER]: 'No GitOps tool found',
  Generated: 'Created by another resource',
  SeveralOwners: 'Several owners',
  OtherOwner: 'Write-back to another resource',
  ReconcileDisabled: 'Not updated by Flux',
  Suspended: 'Suspended',
  NotReady: 'Not ready',
  Overridden: 'Values overridden',
  LivePatches: 'Changed in the cluster too',
};

const named = (names: Record<string, string>, key: string) => (Object.hasOwn(names, key) ? names[key] : key);
const flag = (value: unknown) => (typeof value === 'boolean' ? value : undefined);

export interface GitConnectionNotice {
  /** What a reason means; other reasons as sent. */
  title: string;
  message?: string;
}

const CONNECTION_TITLES: Record<string, string> = {
  ConnectionFailed: 'Connection failed',
  SecretNamespaceNotAllowed: 'Secret in another namespace',
  TokenExpiresSoon: 'Token expires soon',
  TokenExpired: 'The token expired',
  TokenRefused: 'The token is invalid, expired or revoked',
  TokenNotAllowed: 'The token lacks a right that pull requests need',
  Unreachable: "It can't be reached or has a problem",
  RepositoryNotAllowed: "The token doesn't work for all repositories",
  RateLimited: 'It wants fewer requests for now',
  WriteBackDisabled: 'This server opens no pull requests',
};

/** Another token helps. */
export const TOKEN_REASONS = new Set(['TokenExpired', 'TokenRefused', 'TokenExpiresSoon']);
/** Nobody has to do anything: the requests go on by themselves, or this server opens no pull requests. */
export const NOTHING_TO_DO = new Set(['RateLimited', 'WriteBackDisabled']);

/**
 * Why Git is not connected, or what needs attention although it is. Undefined when there is nothing to tell,
 * before the first check, and on older servers.
 */
export function gitConnectionNotice(atelier: AtelierSummary): GitConnectionNotice | undefined {
  const reason = nonEmptyString(atelier.gitProviderReason);
  const message = nonEmptyString(atelier.gitProviderMessage);
  if (atelier.gitProviderConnected === true ? !reason || reason === 'Connected' : !reason && !message) return undefined;
  return { title: reason ? named(CONNECTION_TITLES, reason) : 'Not connected', message };
}

/** status.gitOps for display; undefined when it was not checked, as in metrics-only mode, or when the server is older. */
export function gitOpsView(raw: unknown): GitOpsView | undefined {
  const r = asRecord(raw);
  if (!Array.isArray(r.owners)) return undefined;
  return {
    owners: asList(r.owners)
      .map(asRecord)
      .map((o) => {
        const namespace = nonEmptyString(o.namespace);
        const name = nonEmptyString(o.name) ?? '(unnamed)';
        return {
          tool: named(TOOLS, nonEmptyString(o.tool) ?? 'Unknown tool'),
          kind: nonEmptyString(o.kind) ?? '',
          name: namespace ? `${namespace}/${name}` : name,
          suspended: flag(o.suspended),
          ready: flag(o.ready),
        };
      }),
    warnings: asList(r.warnings)
      .map(asRecord)
      .flatMap((w) => {
        const reason = nonEmptyString(w.reason) ?? '';
        const message = nonEmptyString(w.message);
        return reason || message ? [{ reason, title: named(WARNING_TITLES, reason) || 'Warning', message }] : [];
      }),
    note: nonEmptyString(r.note),
  };
}

/** The tools for the filter of the list: "Flux", "Argo CD and Flux", "None found" or "Not checked". */
export function gitOpsTools(view: GitOpsView | undefined): string {
  if (!view) return 'Not checked';
  return [...new Set(view.owners.map((o) => o.tool))].sort().join(' and ') || 'None found';
}

/** What the list searches in and sorts by: "Flux HelmRelease apps/api Suspended". */
export function gitOpsText(view: GitOpsView | undefined): string {
  if (!view || view.owners.length === 0) return gitOpsTools(view);
  const owners = view.owners.map((o) => `${o.tool} ${o.kind} ${o.name}`).join(', ');
  return [owners, ...view.warnings.map((w) => w.title)].join(' ');
}

const PROVIDERS: Record<string, string> = { github: 'GitHub', gitlab: 'GitLab', bitbucket: 'Bitbucket' };

export function gitProviderLabel(type: unknown): string | undefined {
  const text = nonEmptyString(type);
  return text && named(PROVIDERS, text.toLowerCase());
}

/** The server's name for the provider, or else what the URL tells: only GitLab has /-/merge_requests/. */
function providerOf(provider: unknown, url: unknown): string {
  return nonEmptyString(provider) ?? (/\/-\/merge_requests\/\d/.test(nonEmptyString(url) ?? '') ? 'gitlab' : '');
}

/** "PR #12" or "MR !12" for the last change of a Tailoring in the list. */
export function summaryChangeLabel(t: Pick<TailoringSummary, 'gitProvider' | 'prNumber' | 'prUrl'>): string {
  return changeRequestLabel({ provider: providerOf(t.gitProvider, t.prUrl), number: t.prNumber ?? 0 });
}

/** The same for one Tailoring. With the API v1 only the record of the change names the provider. */
export function statusChangeLabel(status: Tailoring['status']): string {
  const { prNumber, prUrl } = status;
  const record = asList(asRecord(status).changes)
    .map(asRecord)
    .find((c) => {
      // Numbers are per repository, so known URLs must match too.
      const url = nonEmptyString(c.prUrl);
      return isFiniteNumber(prNumber) && c.prNumber === prNumber && (!url || !prUrl || url.toLowerCase() === prUrl.toLowerCase());
    });
  return changeRequestLabel({ provider: providerOf(nonEmptyString(record?.provider) ?? asRecord(status).gitProvider, prUrl), number: prNumber ?? 0 });
}
