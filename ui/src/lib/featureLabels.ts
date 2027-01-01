/** What the server calls its features in `/server-info`, in the words of this UI. */
const LABELS: Record<string, string> = {
  accessRules: 'Access rules',
  agents: 'Agents of other clusters',
  alertEvidence: 'What happened around an alert',
  alertFixes: 'Fixes for alerts',
  alertLogs: 'Logs of alerts',
  alertRoutes: 'Routes for alerts',
  alerts: 'Alerts',
  apiKeys: 'API keys',
  approvals: 'Approval of changes',
  auditEvents: 'History of who did what',
  clusterChanges: 'Changes in the clusters',
  consolidation: 'Node blockers',
  discovery: 'Search for workloads',
  draining: 'Emptying nodes',
  gitWriteback: 'Pull requests',
  incidents: 'Incidents',
  integrations: 'Connections to other services',
  longHistory: 'Usage of the past',
  messages: 'Messages to Slack and Teams',
  policies: 'Policies',
  promotions: 'Promotions of Kargo',
  signIn: 'Sign-in for people',
  webhooks: 'Webhooks of Git',
};

/** A newer server can have features that this UI doesn't know: "someNewThing" becomes "Some new thing". */
export function featureLabel(feature: string): string {
  if (Object.hasOwn(LABELS, feature)) return LABELS[feature];
  const words = feature.replace(/([a-z\d])([A-Z])/g, '$1 $2').replace(/[-_.]+/g, ' ').trim().toLowerCase();
  return words ? words.charAt(0).toUpperCase() + words.slice(1) : feature;
}
