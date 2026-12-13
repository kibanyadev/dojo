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

/** The server's clock block (3.13): `deadline` already carries the time paused; `pause_ends_at` is set while paused. */
export interface ExamClock {
  started_at: string | null;
  deadline: string | null;
  paused_at: string | null;
  pause_used: boolean;
  pause_s: number;
  pause_ends_at: string | null;
}

export interface ExamItem {
  code: string;
  kind: 'machine' | 'rubric';
  title: string;
  body?: string;
  saved_at?: string;
}

/** One part of the work day; the attempt carries them only while `running`. */
export interface ExamPart {
  code: string;
  title: string;
  from: { name: string; role: string } | null;
  body: string;
  items: ExamItem[];
}

/** The attempt's defend block from `submitted` on (3.13); `closed` lags `closes_at` by up to one sweeper pass. */
export interface ExamDefendOpen {
  preparing?: false;
  questions: string[];
  answers: string[];
  closes_at: string;
  closed: boolean;
}

/** The questions are written from the disk's diff after submit (PR 12); until then the block is only this flag. */
export type ExamDefend = ExamDefendOpen | { preparing: true };

export const defendOpen = (a: ExamAttempt): ExamDefendOpen | null => (a.defend && !a.defend.preparing ? a.defend : null);

/** An appeal as the attempt object carries it (3.14, PR 17): `note` only once resolved and not empty. */
export interface ExamAppeal {
  state: 'open' | 'upheld' | 'overturned' | 'void';
  reason: string;
  created_at: string;
  resolved_at: string | null;
  note?: string | null;
}

export interface ExamResultItem {
  code: string;
  title: string;
  passed: boolean;
  summary: string;
}

/** `result` of an attempt (3.13): pending, voided and lost carry only `result`; a published or appealed one carries the rest. */
export interface ExamResultBlock {
  result: string;
  lost_at?: string | null;
  items_passed?: number;
  pass_items?: number;
  published_at?: string | null;
  retry_after?: string | null;
  items?: ExamResultItem[];
  appeal_until?: string | null;
}

/** The attempt object up to the machine block (3.13); later states add fields. */
export interface ExamAttempt {
  id: string;
  role: string;
  role_title: string;
  state: string;
  test_out: boolean;
  time_factor: number;
  server_now?: string;
  clock?: ExamClock;
  parts?: ExamPart[];
  preflight?: ExamCheck[];
  machine?: { state: HostedState; steps: LabStep[]; ready_at: string | null; end_reason: string | null } | null;
  submitted_at?: string | null;
  defend?: ExamDefend | null;
  result?: ExamResultBlock | null;
  appeal?: ExamAppeal | null;
}

export const fetchRules = (role: string) => getJSON<ExamRules>(`/v1/exams/${encodeURIComponent(role)}`);
export const fetchExamAttempt = async () => (await getJSON<{ attempt: ExamAttempt | null }>('/v1/exams/current')).attempt;

export const EXAM_POLL_MS = 10_000;
export const EXAM_START_POLL_MS = 3000;

/** The machine is ready and nobody has connected yet: the work day is open and the clock waits for the terminal (R54). */
export const examNotStarted = (a: ExamAttempt) => a.state === 'preparing' && a.machine?.state === 'ready';

/** Poll while the result is still coming: submitted with defend over, or waiting on a person. */
export function examPollInterval(a: ExamAttempt | null | undefined, now = Date.now()): number | false {
  if (!a) return false;
  if (examNotStarted(a)) return EXAM_START_POLL_MS;
  if (a.state === 'grade_pending') return EXAM_POLL_MS;
  if (a.state !== 'submitted') return false;
  const d = a.defend;
  if (d?.preparing) return EXAM_POLL_MS;
  return !d || d.closed || Date.parse(d.closes_at) <= now ? EXAM_POLL_MS : false;
}

/** The rules and the learner's attempt for one role; an attempt of another role reads as none. */
export function useExam(role: string) {
  const rules = useQuery({ queryKey: examRulesKey(role), queryFn: () => fetchRules(role), retry: false });
  const current = useQuery({ queryKey: EXAM_CURRENT_KEY, queryFn: fetchExamAttempt, retry: false, refetchInterval: (q) => examPollInterval(q.state.data) });
  const attempt = current.data?.role === role ? current.data : null;
  return { rules, current, attempt };
}

export type ExamFailure = 'exam_full' | 'lab_open' | 'not_eligible' | 'not_preflight' | 'exam_started' | 'exam_not_running' | 'exam_machine_lost' | 'pause_used' | 'no_pause' | 'exam_not_paused' | 'defend_closed' | 'appeal_closed' | 'appeal_exists' | 'signed_out' | 'rate_limited' | 'failed';
export type ExamResult = { ok: true; attempt: ExamAttempt | null } | { ok: false; reason: ExamFailure };

/** R68, the lost copy of 3.13. */
export const LOST_MESSAGE = 'Your exam machine stopped working. This attempt does not count. You can start again now. Your answers are kept with the attempt.';

export const EXAM_MESSAGES: Record<Exclude<ExamFailure, 'signed_out'>, string> = {
  exam_full: 'All exam machines are in use. Try again in a few minutes. Your clock has not started.',
  lab_open: 'You have a hosted lab running. Stop it, then start the exam.',
  not_eligible: 'You cannot start this exam right now. The reasons are on this page.',
  not_preflight: 'This attempt already moved on. Reloading.',
  exam_started: 'The exam has started, so it cannot be canceled.',
  exam_not_running: 'The exam is not running. Reloading.',
  exam_machine_lost: LOST_MESSAGE,
  pause_used: 'Your one pause is already used.',
  no_pause: 'This exam has no pause.',
  exam_not_paused: 'The clock is already running. Reloading.',
  defend_closed: 'The time to answer is over. Reloading.',
  appeal_closed: 'The time to appeal is over. Reloading.',
  appeal_exists: 'You already appealed this result. Reloading.',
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
  if (code === 'lab_open' || code === 'not_preflight' || code === 'exam_started' || code === 'exam_not_running' || code === 'exam_machine_lost' || code === 'pause_used' || code === 'no_pause' || code === 'exam_not_paused' || code === 'defend_closed' || code === 'appeal_closed' || code === 'appeal_exists') return { ok: false, reason: code };
  return { ok: false, reason: 'failed' };
}

/** POST /v1/exams/{role}/attempts: creates the preflight attempt, or returns the open one of this role. */
export const createAttempt = (role: string, testOut = false) => call(`/v1/exams/${encodeURIComponent(role)}/attempts`, 'POST', { test_out: testOut });
/** POST /v1/exams/current/start: the learner confirmed the time; the attempt goes to preparing. */
export const startAttempt = () => call('/v1/exams/current/start', 'POST', { confirm_time: true });
/** DELETE /v1/exams/current: cancels a preflight or preparing attempt. */
export const cancelAttempt = () => call('/v1/exams/current', 'DELETE');

/** POST /v1/exams/current/pause and /resume: the one pause; the server moves the deadline by the time paused. */
export const pauseAttempt = () => call('/v1/exams/current/pause', 'POST');
export const resumeAttempt = () => call('/v1/exams/current/resume', 'POST');
/** POST /v1/exams/current/submit: the learner confirmed; `exam_machine_lost` means the attempt is now lost (R68). */
export const submitAttempt = () => call('/v1/exams/current/submit', 'POST', { confirm: true });

/** POST /v1/exams/attempts/{id}/appeal: one appeal per attempt, a reason of 1 to 1,000 characters; answers the appealed attempt. */
export const appealAttempt = (id: string, reason: string) => call(`/v1/exams/attempts/${encodeURIComponent(id)}/appeal`, 'POST', { reason });

/** POST /v1/exams/current/defend/close: send the answers (`skipped` false) or skip; answers the attempt. */
export const closeDefend = (skipped: boolean) => call('/v1/exams/current/defend/close', 'POST', { skipped });

export type SaveResult = { ok: true; saved_at: string } | { ok: false; reason: 'not_running' | 'not_found' | 'signed_out' | 'rate_limited' | 'failed' };

/** The UTF-8 bound of one answer box (limits.MaxAnswerBytes). */
export const EXAM_ANSWER_MAX_BYTES = 24576;

/** PUT /v1/exams/current/answers/{item}: one answer box, at most 20,000 characters and 24,576 bytes. */
export async function saveAnswer(item: string, body: string, keepalive = false): Promise<SaveResult> {
  let res: Response;
  try {
    res = await apiFetch(`/v1/exams/current/answers/${encodeURIComponent(item)}`, { method: 'PUT', body: JSON.stringify({ body }), ...(keepalive ? { keepalive: true } : {}) });
  } catch {
    return { ok: false, reason: 'failed' };
  }
  if (res.ok) {
    try {
      return { ok: true, saved_at: ((await res.json()) as { saved_at: string }).saved_at };
    } catch {
      return { ok: false, reason: 'failed' };
    }
  }
  if (res.status === 401) return { ok: false, reason: 'signed_out' };
  if (res.status === 429) return { ok: false, reason: 'rate_limited' };
  if (res.status === 404) return { ok: false, reason: 'not_found' };
  if (res.status === 409 && (await errorCode(res)) === 'exam_not_running') return { ok: false, reason: 'not_running' };
  return { ok: false, reason: 'failed' };
}

/** PUT /v1/exams/current/defend/{n}: one defend answer, at most 2,000 characters; `defend_closed` reads as `not_running`. */
export async function saveDefend(n: number, answer: string, keepalive = false): Promise<SaveResult> {
  let res: Response;
  try {
    res = await apiFetch(`/v1/exams/current/defend/${n}`, { method: 'PUT', body: JSON.stringify({ answer }), ...(keepalive ? { keepalive: true } : {}) });
  } catch {
    return { ok: false, reason: 'failed' };
  }
  if (res.ok) {
    try {
      return { ok: true, saved_at: ((await res.json()) as { saved_at: string }).saved_at };
    } catch {
      return { ok: false, reason: 'failed' };
    }
  }
  if (res.status === 401) return { ok: false, reason: 'signed_out' };
  if (res.status === 429) return { ok: false, reason: 'rate_limited' };
  if (res.status === 404) return { ok: false, reason: 'not_found' };
  if (res.status === 409 && (await errorCode(res)) === 'defend_closed') return { ok: false, reason: 'not_running' };
  return { ok: false, reason: 'failed' };
}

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
