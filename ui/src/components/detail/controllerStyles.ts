import type { ControllerTone } from '@/lib/tailoringDetail';

export const CONTROLLER_TEXT: Record<ControllerTone, string> = {
  hpa: 'text-hpa',
  keda: 'text-keda',
  vpa: 'text-vpa',
  warn: 'text-warn',
  none: 'text-warn',
  unknown: 'text-muted-foreground',
};

export const CONTROLLER_CELL: Record<ControllerTone, string> = {
  hpa: 'border-hpa/30 bg-hpa/[0.06]',
  keda: 'border-keda/30 bg-keda/[0.06]',
  vpa: 'border-vpa/40 bg-vpa/[0.07]',
  warn: 'border-warn/40 bg-warn/[0.06]',
  none: 'border-dashed border-warn/30 bg-warn/[0.04]',
  unknown: 'border-dashed border-border',
};
