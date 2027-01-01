import { Link } from 'react-router';
import { overruling, type Policy, type PolicyInput } from '@/lib/policies';
import { policyPath } from '@/lib/paths';
import { Urgent } from '../Urgent';

const SHOWN = 5;

/** A policy that only recommends protects nothing from one with a higher priority that makes changes. */
export function Overruled({ policy, others }: { policy: Pick<PolicyInput, 'priority' | 'mode' | 'enabled'> & Pick<Policy, 'scope'>; others: Policy[] }) {
  const over = overruling(policy, others);
  if (over.length === 0) return null;
  return (
    <Urgent tone="warn" title="This policy doesn't stop all changes">
      Where these also match, they decide, because they have a higher priority:{' '}
      {over.slice(0, SHOWN).map((p, i) => (
        <span key={p.name}>
          {i > 0 && ', '}
          <Link to={policyPath(p.name)} className="underline underline-offset-2">
            {p.name}
          </Link>{' '}
          ({p.priority})
        </span>
      ))}
      {over.length > SHOWN && ` and ${over.length - SHOWN} more`}.
    </Urgent>
  );
}
