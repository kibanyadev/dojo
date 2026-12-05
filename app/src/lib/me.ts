import { useQuery } from '@tanstack/react-query';
import { apiFetch } from './api';
import { errorCode } from './settings';

/** The month's hosted hours (technical-design 3.12); `out` is under a minute left. */
export interface Quota {
  plan: string;
  month: string;
  used_s: number;
  allowance_s: number;
  left_s: number;
  state: 'ok' | 'low' | 'out';
  resets_at: string;
}

export interface Me {
  id: string;
  username: string;
  github_login: string;
  email: string | null;
  language: string;
  usage_stats: boolean;
  analytics_consent: boolean | null;
  /** Hosted labs are open and a runner is configured (3.11); absent on an older API, read as false. */
  hosted_open?: boolean;
  /** The learner chose hosted labs (O3 or Settings); absent on an older API, read as false. */
  hosted_default?: boolean;
  /** Exams get 1.5x time (3.13); absent on an older API, read as false. */
  extra_time?: boolean;
  /** An exam attempt is preparing, running or paused (R61); absent on an older API, read as false. */
  exam_open?: boolean;
  /** Hosted hours this month, read fresh on every call; absent on an older API. */
  quota?: Quota;
}

export const ME_KEY = ['me'] as const;

/** Thrown by fetchMe when the session is valid but the account is suspended. */
export class SuspendedError extends Error {
  constructor() {
    super('account_suspended');
  }
}

/** The signed-in learner, or null when the API answers 401 (signed out). Anything else is an error. */
export async function fetchMe(): Promise<Me | null> {
  const res = await apiFetch('/v1/me');
  if (res.status === 401) return null;
  if (res.status === 403 && (await errorCode(res)) === 'account_suspended') throw new SuspendedError();
  if (!res.ok) throw new Error(`GET /v1/me answered ${res.status}`);
  return (await res.json()) as Me;
}

export function useMe() {
  return useQuery({ queryKey: ME_KEY, queryFn: fetchMe, retry: false, staleTime: 30_000 });
}
