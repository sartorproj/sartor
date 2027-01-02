import { access } from '@/pages/access/area';
import { alerts } from '@/pages/alerts/area';
import { changes } from '@/pages/changes/area';
import { clusters } from '@/pages/clusters/area';
import { home } from '@/pages/home/area';
import { integrations } from '@/pages/integrations/area';
import { nodes } from '@/pages/nodes/area';
import { policies } from '@/pages/policies/area';
import { savings } from '@/pages/savings/area';
import { settings } from '@/pages/settings/area';
import { workloads } from '@/pages/workloads/area';
import type { Area } from './types';

/** All areas, in the order of the navigation. */
export const AREAS: Area[] = [home, workloads, savings, nodes, changes, alerts, clusters, policies, integrations, access, settings];
