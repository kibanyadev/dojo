import { apiFetch } from './api';
import { errorCode } from './settings';
import { READ_MESSAGES } from './read';

export type Channel = 'push' | 'email';

export interface Pref {
  kind: string;
  push: boolean | null;
  email: boolean | null;
}

export interface NotificationPrefs {
  time_zone: string;
  quiet_hours: { from: string; to: string };
  prefs: Pref[];
}

export interface PushSubscriptionRow {
  id: string;
  device_label: string;
  created_at: string;
  last_success_at: string | null;
}

export const NOTIFICATIONS_KEY = ['notifications'] as const;
export const SUBSCRIPTIONS_KEY = ['push-subscriptions'] as const;

/** Canvas S3 rows: order and copy. `New story moment` has no row: no E-code sends it (design 3.10). */
export const KIND_COPY: Record<string, { label: string; push?: string; email?: string }> = {
  check: { label: 'dojo check results', push: 'Pass or fail, as soon as the lab finishes' },
  role_passed: { label: 'Role passed', push: 'The moment it happens', email: 'Once per role, with what you can do now' },
  exam: { label: 'Role exams', push: 'When one opens and an hour before it closes' },
  story: { label: 'Story tickets', push: 'At most one a day, never 22:00 to 08:00' },
  weekly: { label: 'Weekly summary', email: 'Tickets passed, what is next' },
  news: { label: 'Product news', email: 'A few times a year' },
};
export const KIND_ORDER = ['check', 'role_passed', 'exam', 'story', 'weekly', 'news'];

export type NotifFailure = 'signed_out' | 'suspended' | 'rate_limited' | 'failed';

export const NOTIF_MESSAGES: Record<NotifFailure, string> = {
  signed_out: 'Your session ended. Sign in again.',
  suspended: 'This account is suspended.',
  rate_limited: READ_MESSAGES.rate_limited,
  failed: 'Could not save. Please try again.',
};

export class NotifError extends Error {
  constructor(readonly reason: NotifFailure) {
    super(`notifications: ${reason}`);
  }
}

async function failure(res: Response): Promise<NotifFailure> {
  if (res.status === 401) return 'signed_out';
  if (res.status === 429) return 'rate_limited';
  if (res.status === 403 && (await errorCode(res)) === 'account_suspended') return 'suspended';
  return 'failed';
}

async function parse(res: Response): Promise<NotificationPrefs> {
  const body = (await res.json()) as Partial<NotificationPrefs>;
  if (!body || !Array.isArray(body.prefs)) throw new NotifError('failed');
  return body as NotificationPrefs;
}

/** GET /v1/me/notifications. */
export async function fetchNotifications(): Promise<NotificationPrefs> {
  let res: Response;
  try {
    res = await apiFetch('/v1/me/notifications');
  } catch {
    throw new NotifError('failed');
  }
  if (!res.ok) throw new NotifError(await failure(res));
  try {
    return await parse(res);
  } catch {
    throw new NotifError('failed');
  }
}

export type PrefChanges = Record<string, Partial<Record<Channel, boolean>>>;

export type PutResult = { ok: true; data: NotificationPrefs } | { ok: false; reason: NotifFailure };

/** PUT /v1/me/notifications with only the changed kinds and channels: one call spends one write of the shared budget. */
export async function putNotifications(changes: PrefChanges): Promise<PutResult> {
  const prefs = Object.entries(changes).map(([kind, c]) => ({ kind, ...c }));
  let res: Response;
  try {
    res = await apiFetch('/v1/me/notifications', { method: 'PUT', body: JSON.stringify({ prefs }) });
  } catch {
    return { ok: false, reason: 'failed' };
  }
  if (!res.ok) return { ok: false, reason: await failure(res) };
  try {
    return { ok: true, data: await parse(res) };
  } catch {
    return { ok: false, reason: 'failed' };
  }
}

/** GET /v1/push/subscriptions. */
export async function fetchSubscriptions(): Promise<PushSubscriptionRow[]> {
  let res: Response;
  try {
    res = await apiFetch('/v1/push/subscriptions');
  } catch {
    throw new NotifError('failed');
  }
  if (!res.ok) throw new NotifError(await failure(res));
  try {
    const body = (await res.json()) as { subscriptions?: PushSubscriptionRow[] } | PushSubscriptionRow[];
    const list = Array.isArray(body) ? body : body.subscriptions;
    return Array.isArray(list) ? list : [];
  } catch {
    throw new NotifError('failed');
  }
}

/** DELETE /v1/push/subscriptions/{id}; 404 means it is already gone. */
export async function deleteSubscription(id: string, signal?: AbortSignal): Promise<{ ok: true; gone: boolean } | { ok: false; reason: NotifFailure }> {
  let res: Response;
  try {
    res = await apiFetch(`/v1/push/subscriptions/${encodeURIComponent(id)}`, { method: 'DELETE', signal });
  } catch {
    return { ok: false, reason: 'failed' };
  }
  if (res.status === 204 || res.status === 404) return { ok: true, gone: res.status === 404 };
  return { ok: false, reason: await failure(res) };
}

export type PushPermission = NotificationPermission | 'unsupported';

export function pushPermission(): PushPermission {
  return typeof Notification === 'undefined' ? 'unsupported' : Notification.permission;
}
