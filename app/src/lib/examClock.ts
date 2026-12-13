import type { ExamAttempt } from './exam';

/** Warnings at 30, 10 and 5 minutes left (2.7); a banner is text, never color or sound alone. */
export const WARN_MINUTES = [30, 10, 5] as const;

/**
 * Seconds left on the server's clock. `receivedAt` is the client time the attempt arrived, so the estimate of the
 * server's now is `server_now` plus the time since, and the client clock's offset never matters. Paused: frozen at `paused_at`.
 */
export function examLeft(a: ExamAttempt, receivedAt: number, now: number): number | null {
  const deadline = a.clock?.deadline;
  if (!deadline || !a.server_now) return null;
  const at = a.clock?.paused_at ? Date.parse(a.clock.paused_at) : Date.parse(a.server_now) + (now - receivedAt);
  return Math.max(0, Math.round((Date.parse(deadline) - at) / 1000));
}

/** Seconds of the pause left before the clock restarts on its own. */
export function pauseLeft(a: ExamAttempt, receivedAt: number, now: number): number | null {
  const ends = a.clock?.pause_ends_at;
  if (!ends || !a.server_now) return null;
  return Math.max(0, Math.round((Date.parse(ends) - (Date.parse(a.server_now) + (now - receivedAt))) / 1000));
}

/** The most urgent warning crossed, in minutes, or null. */
export function warningFor(left: number): number | null {
  if (left <= 0) return null;
  return [...WARN_MINUTES].reverse().find((m) => left <= m * 60) ?? null;
}

/** "10:42" in the learner's own time zone. */
export const hhmm = (at: string | number) => new Date(at).toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit' });

/** "4:30" for 16200 seconds. */
export function hoursMinutes(seconds: number): string {
  const m = Math.round(seconds / 60);
  return `${Math.floor(m / 60)}:${String(m % 60).padStart(2, '0')}`;
}

/** "11:20" for 680 seconds. */
export function minutesSeconds(seconds: number): string {
  const s = Math.max(0, Math.round(seconds));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
}

/** Seconds left to answer defend, on the server's clock; 0 once `closes_at` has passed even while `closed` still lags. */
export function defendLeft(a: ExamAttempt, receivedAt: number, now: number): number | null {
  const ends = a.defend && !a.defend.preparing ? a.defend.closes_at : undefined;
  if (!ends || !a.server_now) return null;
  return Math.max(0, Math.round((Date.parse(ends) - (Date.parse(a.server_now) + (now - receivedAt))) / 1000));
}
