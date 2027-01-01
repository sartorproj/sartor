import type { ComponentProps } from 'react';
import { Link } from 'react-router';
import { tailoringPath, withClusters } from '@/lib/paths';
import { useSelectedClusters } from '@/lib/server';

export interface LinkedTailoring {
  namespace: string;
  tailoring: string;
  cluster?: string;
  /** The page of the workload, when it is known. */
  path?: string;
}

/** A link to the page of a Tailoring's workload that keeps the picked cluster. */
export function TailoringLink({ of, ...props }: { of: LinkedTailoring } & Omit<ComponentProps<typeof Link>, 'to'>) {
  const [selected] = useSelectedClusters();
  if (!of.path && !of.tailoring) return <span>{props.children}</span>;
  return <Link to={withClusters(of.path ?? tailoringPath(of.namespace, of.tailoring, of.cluster), selected)} {...props} />;
}
