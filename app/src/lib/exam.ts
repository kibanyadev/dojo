import { useQuery } from '@tanstack/react-query';
import { apiFetch } from './api';
import { hoursLeftText, type HostedState, type LabStep } from './lab';
import { getJSON } from './read';
import { errorCode } from './settings';

/** Prefix of every exam query, so one invalidation (the `exam` stream event) refreshes rules and attempt together. */
export const EXAM_KEY = ['exam'] as const;
export const EXAM_CURRENT_KEY = ['exam', 'current'] as const;
export const examRulesKey = (role: string) => ['exam', 'rules', role] as const;

/** One unmet rule of R60 (technical-design 3.13); the extra field depends on the code. */
export interface ExamReason {
  code: string;
  count?: number;
  role?: string;
  retry_after?: string;
}

/** GET /v1/exams/{role}. */
export interface ExamRules {
  role: string;
  title: string;
  ready: boolean;
  duration_s: number;
  pause_s: number;
  pass_items: number;
  items_total: number;
  time_factor: number;
  parts: { code: string; title: string }[];
  test_out_allowed: boolean;
  can_start: boolean;
  reasons: ExamReason[];
  passed: boolean;
  current: { id: string; state: string } | null;
}

export interface ExamCheck {
  id: 'rules' | 'hosted_lab' | 'exam_slot' | 'cli_version' | 'ssh' | 'local_lab';
  status: 'ok' | 'failed' | 'warn' | 'skipped' | 'unknown';
  version?: string;
}

/** The attempt object up to the machine block (3.13); later states add fields. */
export interface ExamAttempt {
  id: string;
  role: string;
  role_title: string;
  state: string;
  test_out: boolean;
  time_factor: number;
  preflight?: ExamCheck[];
  machine?: { state: HostedState; steps: LabStep[]; ready_at: string | null; end_reason: string | null } | null;
}

export const fetchRules = (role: string) => getJSON<ExamRules>(`/v1/exams/${encodeURIComponent(role)}`);
export const fetchExamAttempt = async () => (await getJSON<{ attempt: ExamAttempt | null }>('/v1/exams/current')).attempt;

/** The rules and the learner's attempt for one role; an attempt of another role reads as none. */
export function useExam(role: string) {
  const rules = useQuery({ queryKey: examRulesKey(role), queryFn: () => fetchRules(role), retry: false });
  const current = useQuery({ queryKey: EXAM_CURRENT_KEY, queryFn: fetchExamAttempt, retry: false });
  const attempt = current.data?.role === role ? current.data : null;
  return { rules, current, attempt };
}

export type ExamFailure = 'exam_full' | 'lab_open' | 'not_eligible' | 'not_preflight' | 'exam_started' | 'signed_out' | 'rate_limited' | 'failed';
export type ExamResult = { ok: true; attempt: ExamAttempt | null } | { ok: false; reason: ExamFailure };

export const EXAM_MESSAGES: Record<Exclude<ExamFailure, 'signed_out'>, string> = {
  exam_full: 'All exam machines are in use. Try again in a few minutes. Your clock has not started.',
  lab_open: 'You have a hosted lab running. Stop it, then start the exam.',
  not_eligible: 'You cannot start this exam right now. The reasons are on this page.',
  not_preflight: 'This attempt already moved on. Reloading.',
  exam_started: 'The exam has started, so it cannot be canceled.',
  rate_limited: 'Too many tries in a row. Wait a minute and try again.',
  failed: 'Something went wrong. Please try again.',
};

async function call(path: string, method: 'POST' | 'DELETE', body?: object): Promise<ExamResult> {
  let res: Response;
  try {
    res = await apiFetch(path, { method, body: body && JSON.stringify(body) });
  } catch {
    return { ok: false, reason: 'failed' };
  }
  if (res.status === 204) return { ok: true, attempt: null };
  if (res.ok) {
    try {
      return { ok: true, attempt: ((await res.json()) as { attempt?: ExamAttempt }).attempt ?? null };
    } catch {
      return { ok: false, reason: 'failed' };
    }
  }
  if (res.status === 401) return { ok: false, reason: 'signed_out' };
  if (res.status === 403) return { ok: false, reason: 'not_eligible' };
  if (res.status === 429) return { ok: false, reason: 'rate_limited' };
  if (res.status === 503) return { ok: false, reason: 'exam_full' };
  const code = res.status === 409 ? await errorCode(res) : '';
  if (code === 'lab_open' || code === 'not_preflight' || code === 'exam_started') return { ok: false, reason: code };
  return { ok: false, reason: 'failed' };
}

/** POST /v1/exams/{role}/attempts: creates the preflight attempt, or returns the open one of this role. */
export const createAttempt = (role: string, testOut = false) => call(`/v1/exams/${encodeURIComponent(role)}/attempts`, 'POST', { test_out: testOut });
/** POST /v1/exams/current/start: the learner confirmed the time; the attempt goes to preparing. */
export const startAttempt = () => call('/v1/exams/current/start', 'POST', { confirm_time: true });
/** DELETE /v1/exams/current: cancels a preflight or preparing attempt. */
export const cancelAttempt = () => call('/v1/exams/current', 'DELETE');

/** "3 hours", "1 hour", "4 h 30 min". */
export function durationText(seconds: number): string {
  const h = seconds / 3600;
  return Number.isInteger(h) ? `${h} ${h === 1 ? 'hour' : 'hours'}` : hoursLeftText(seconds);
}

/** "3:00:00", the clock before it starts. */
export function clockText(seconds: number): string {
  const s = Math.max(0, Math.round(seconds));
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${Math.floor(s / 3600)}:${pad(Math.floor((s % 3600) / 60))}:${pad(s % 60)}`;
}

const WORDS = ['No', 'One', 'Two', 'Three', 'Four', 'Five', 'Six', 'Seven', 'Eight'];
export const countWord = (n: number) => WORDS[n] ?? String(n);

const longDate = (iso: string) => new Date(iso).toLocaleDateString('en-GB', { day: 'numeric', month: 'long', timeZone: 'UTC' });

/** Each unmet rule in words, with the page that helps (R60). */
export function reasonText(r: ExamReason, roleTitle: string): { text: string; to?: string; link?: string } {
  switch (r.code) {
    case 'exam_not_ready':
      return { text: 'This exam is not ready yet. We will tell you when it opens.' };
    case 'passed':
      return { text: `You have already passed ${roleTitle}.`, to: '/path', link: 'Back to your path' };
    case 'tickets_left':
      return { text: `${r.count ?? 'Some'} ${r.count === 1 ? 'ticket is' : 'tickets are'} left before the exam.`, to: '/path', link: 'Go to your path' };
    case 'open_attempt':
      return { text: 'You have another exam open.', ...(r.role && { to: `/exam/${r.role}`, link: 'Go to it' }) };
    case 'retry_wait':
      return { text: r.retry_after ? `You can try again on ${longDate(r.retry_after)}.` : 'You can try again in a few days.', to: '/practice', link: 'Practice meanwhile' };
    case 'supporter_only':
      return { text: 'This exam is for supporters.' };
    default:
      return { text: 'A rule for this exam is not met.' };
  }
}
