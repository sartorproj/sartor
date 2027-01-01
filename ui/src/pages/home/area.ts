import { House } from 'lucide-react';
import type { Area } from '@/areas/types';
import { regressionAttention } from './regressions';

export const home: Area = {
  id: 'home',
  nav: { label: 'Home', icon: House, to: '/', words: ['overview', 'dashboard', 'start'] },
  routes: { '/': () => import('./Home') },
  attention: [regressionAttention],
};
