import type { ServerState } from './server';
import type { Schemas } from './v2/client';

type Info = Schemas['ServerInfo'] | undefined;

/** As `/server-info` names them. Servers from before these features send no list at all. */
export type Feature = 'integrations' | 'alerts' | 'messages' | 'alertEvidence' | 'alertLogs' | 'alertFixes' | 'alertRoutes' | 'clusterChanges' | 'promotions' | 'draining';

/** Why a feature that the server knows is off. Undefined when it is on, and when the server doesn't know it. */
export const offReason = (info: Info, feature: Feature): string | undefined => info?.missing.find((m) => m.feature === feature)?.reason;

/** Whether the server is new enough for a feature, on or off. */
export const knowsFeature = (info: Info, feature: Feature): boolean => !!info?.features?.includes(feature) || offReason(info, feature) !== undefined;

/** `features` also has what isn't set up, which `missing` then explains. */
export const hasFeature = (info: Info, feature: Feature): boolean => !!info?.features?.includes(feature) && offReason(info, feature) === undefined;

export const needs = (feature: Feature) => ({ info }: ServerState) => hasFeature(info, feature);
export const knows = (feature: Feature) => ({ info }: ServerState) => knowsFeature(info, feature);
export const whyOff = (feature: Feature) => ({ info }: ServerState) => offReason(info, feature);
