import { Link } from 'react-router';
import { Button } from '@/components/ui/button';
import { useFollowing } from './useFollowing';

/** Left out for those who may not choose. */
export function FollowAction() {
  const { to, label } = useFollowing();
  if (!to) return null;
  return (
    <Button asChild>
      <Link to={to}>{label}</Link>
    </Button>
  );
}
