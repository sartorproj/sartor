import { useMutation } from '@tanstack/react-query';
import { logoutTarget } from '@/lib/session';
import { apiV2 } from '@/lib/v2/api';

export const useSignOut = () =>
  useMutation({
    mutationFn: apiV2.logout,
    // As a new page, so that nothing of this session stays in memory. The address can contain an ID
    // token, so it only replaces this one in the history and is kept nowhere.
    onSuccess: ({ redirectTo }) => window.location.replace(logoutTarget(redirectTo)),
  });
