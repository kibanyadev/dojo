import { apiFetch } from './api';
import { getJSON, ReadError } from './read';
import { errorCode } from './settings';
import type { Quota } from './me';

/** The learner's view of a hosted lab (technical-design 3.11); M5b adds `running`. */
export type HostedState = 'queued' | 'preparing' | 'ready' | 'running' | 'stopping' | 'ended' | 'failed';
export type StepId = 'machine' | 'boot' | 'setup' | 'key';
export type StepState = 'waiting' | 'active' | 'done' | 'failed' | 'skipped';

export interface LabStep {
  id: StepId;
  state: StepState;
}

/** The `lab` object of GET /v1/labs/current, POST /v1/labs and DELETE /v1/labs/current. */
export interface HostedLab {
  id: string;
  item_id: string;
  item_title: string;
  state: HostedState;
  queue_position: number | null;
  from_pool: boolean;
  steps: LabStep[];
  created_at: string;
  ready_at: string | null;
  expires_at: string | null;
  ended_at: string | null;
  end_reason: string | null;
  /** M5b (3.12): when 15 quiet minutes stop the lab; set while ready or running. */
  idle_stop_at?: string | null;
  /** M5b: when the month's hours run out; set while running. */
  quota_ends_at?: string | null;
  ssh?: { host: string; port: number; user: string; host_key: string } | null;
}

export const LAB_KEY = ['lab', 'current'] as const;

/** The step words of the H1 board (they win over 3.11's where they differ); the ids stay. */
export const STEP_LABELS: Record<StepId, string> = {
  machine: 'Reserving a machine for you',
  boot: 'Starting it',
  setup: 'Breaking the server (on purpose)',
  key: 'Connecting your terminal',
};

/** What `dojo start` prints for the same step once done (3.11, CLI). */
export const STEP_CLI_DONE: Record<StepId, string> = {
  machine: 'Found a machine',
  boot: 'Machine started',
  setup: 'Server broken on purpose',
  key: 'Your key is on it',
};

export const STEP_STATE_WORDS: Record<StepState, string> = {
  waiting: 'Waiting',
  active: 'In progress',
  done: 'Done',
  failed: 'Failed',
  skipped: 'Skipped',
};

/** GET /v1/labs/current. `null` when there is none, and also when the API has no runner (404). */
export async function fetchLab(): Promise<HostedLab | null> {
  try {
    const body = await getJSON<{ lab: HostedLab | null }>('/v1/labs/current');
    return body.lab ?? null;
  } catch (e) {
    if (e instanceof ReadError && e.reason === 'not_found') return null;
    throw e;
  }
}

export type LabFailure = 'lab_open' | 'hours_used' | 'closed' | 'rate_limited' | 'suspended' | 'signed_out' | 'not_found' | 'failed';
export type LabResult = { ok: true; lab: HostedLab | null } | { ok: false; reason: LabFailure };

export const LAB_MESSAGES: Record<Exclude<LabFailure, 'signed_out' | 'hours_used'>, string> = {
  lab_open: 'You already have a hosted machine running. Stop it before you start another.',
  closed: 'Hosted labs are coming soon.',
  rate_limited: 'You started several machines in a row. Try again in a few minutes.',
  suspended: 'This account is suspended, so it cannot start a machine.',
  not_found: 'That ticket is not available on a hosted machine.',
  failed: 'Something went wrong. Please try again.',
};

async function labBody(res: Response): Promise<HostedLab | null> {
  try {
    return ((await res.json()) as { lab?: HostedLab | null }).lab ?? null;
  } catch {
    return null;
  }
}

/** POST /v1/labs from the web: no key in the body, the API reads the newest token's key (3.11). */
export async function startLab(itemId: string): Promise<LabResult> {
  let res: Response;
  try {
    res = await apiFetch('/v1/labs', { method: 'POST', body: JSON.stringify({ item_id: itemId }) });
  } catch {
    return { ok: false, reason: 'failed' };
  }
  if (res.status === 200 || res.status === 202) return { ok: true, lab: await labBody(res) };
  if (res.status === 401) return { ok: false, reason: 'signed_out' };
  const code = await errorCode(res);
  if (res.status === 403 && code === 'account_suspended') return { ok: false, reason: 'suspended' };
  if (res.status === 403 && code === 'hosted_closed') return { ok: false, reason: 'closed' };
  if (res.status === 403 && code === 'hours_used') return { ok: false, reason: 'hours_used' };
  if (res.status === 409) return { ok: false, reason: 'lab_open' };
  if (res.status === 404) return { ok: false, reason: 'not_found' };
  if (res.status === 429) return { ok: false, reason: 'rate_limited' };
  return { ok: false, reason: 'failed' };
}

/** DELETE /v1/labs/current: Cancel while queued, Stop when ready. 204 means nothing was active. */
export async function stopLab(): Promise<LabResult> {
  let res: Response;
  try {
    res = await apiFetch('/v1/labs/current', { method: 'DELETE' });
  } catch {
    return { ok: false, reason: 'failed' };
  }
  if (res.status === 204) return { ok: true, lab: null };
  if (res.status === 202) return { ok: true, lab: await labBody(res) };
  if (res.status === 401) return { ok: false, reason: 'signed_out' };
  if (res.status === 403 && (await errorCode(res)) === 'account_suspended') return { ok: false, reason: 'suspended' };
  if (res.status === 429) return { ok: false, reason: 'rate_limited' };
  return { ok: false, reason: 'failed' };
}

/** Share of the progress bar: a done step counts one, the active one half, a skipped one nothing at all. */
export function labProgress(lab: Pick<HostedLab, 'state' | 'steps'>): number {
  if (lab.state === 'ready') return 100;
  const steps = lab.steps.filter((s) => s.state !== 'skipped');
  if (steps.length === 0) return 0;
  const units = steps.reduce((n, s) => n + (s.state === 'done' ? 1 : s.state === 'active' ? 0.5 : 0), 0);
  return Math.round((units / steps.length) * 100);
}

/** "14:32", in the learner's own time zone. */
export function clockTime(iso: string | null): string {
  const t = iso ? new Date(iso) : null;
  if (!t || Number.isNaN(t.getTime())) return '';
  return t.toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' });
}

export interface Outcome {
  /** The heading of the page. */
  title: string;
  /** The sentence under it, when the state needs one. */
  detail: string;
}

/** The words of a failed lab, by `end_reason` (3.11, Web table). Anything unknown reads as a start that failed. */
export function failedOutcome(reason: string | null): Outcome & { reportable: boolean } {
  if (reason === 'setup') return { title: "This ticket's setup failed on our side.", detail: 'Tell us what happened, or try again.', reportable: true };
  if (reason === 'queue_timeout') return { title: 'No machine freed up in 30 minutes.', detail: 'Nothing was started. Try again when you are ready.', reportable: false };
  return { title: 'The machine did not start.', detail: 'Nothing was lost. Try again.', reportable: false };
}

/** The words of an ended lab. `expired` is the 90 minute limit; any other reason is a stop. */
export function endedOutcome(reason: string | null, quota?: Quota): Outcome {
  const safe = 'Your work in the repo is safe.';
  if (reason === 'idle') return { title: 'Your machine has stopped.', detail: `It stopped after 15 minutes without typing. ${safe}` };
  if (reason === 'quota') return { title: 'Your machine has stopped.', detail: `${hoursUsedText(quota)} ${safe}` };
  if (reason === 'expired') return { title: 'Your machine has stopped.', detail: `It reached its 90 minute limit. ${safe}` };
  return { title: 'Your machine has stopped.', detail: safe };
}

/** One sentence for the screen-reader live region; it changes exactly when something the learner should hear changes. */
export function announcement(lab: HostedLab | null): string {
  if (!lab) return '';
  switch (lab.state) {
    case 'queued':
      return lab.queue_position ? `All hosted machines are busy. You are number ${lab.queue_position} in line.` : 'All hosted machines are busy. You are in line.';
    case 'preparing': {
      const active = lab.steps.find((s) => s.state === 'active');
      const done = lab.steps.filter((s) => s.state === 'done').length;
      const total = lab.steps.filter((s) => s.state !== 'skipped').length || lab.steps.length;
      return active ? `Step ${Math.min(done + 1, total)} of ${total}: ${STEP_LABELS[active.id]}.` : 'Preparing your machine.';
    }
    case 'ready':
    case 'running':
      return 'Your machine is ready.';
    case 'stopping':
      return 'Stopping your machine.';
    case 'ended':
      return endedOutcome(lab.end_reason).title;
    case 'failed':
      return failedOutcome(lab.end_reason).title;
  }
}

/** The text of a refused start, or of an ended `quota` lab (3.12). Month and reset date come from the quota, in UTC. */
export function hoursUsedText(quota?: Quota): string {
  const when = (o: Intl.DateTimeFormatOptions, iso: string) => new Date(iso).toLocaleDateString('en-GB', { ...o, timeZone: 'UTC' });
  const month = quota ? when({ month: 'long' }, `${quota.month}-01T00:00:00Z`) : 'this month';
  const reset = quota ? ` They reset on ${when({ day: 'numeric', month: 'long' }, quota.resets_at)}.` : '';
  return `You have used your hosted hours for ${month}.${reset} Local labs on your own computer have no limit.`;
}

/** "6 h 40 min", "45 min", "10 h". */
export function hoursLeftText(seconds: number): string {
  const mins = Math.max(0, Math.floor(seconds / 60));
  const h = Math.floor(mins / 60);
  const m = mins % 60;
  return [h > 0 && `${h} h`, (m > 0 || h === 0) && `${m} min`].filter(Boolean).join(' ');
}

/** The hours line under the terminal; `out` is the same text as an ended `quota` lab. */
export function hoursLine(quota: Quota): string {
  if (quota.state === 'out') return hoursUsedText(quota);
  const left = `Hosted hours left this month: ${hoursLeftText(quota.left_s)}.`;
  return quota.state === 'low' ? `${left} They are running low.` : left;
}

export const IDLE_WARN_MS = 3 * 60_000;
export const QUOTA_WARN_MS = 10 * 60_000;

/** The warnings of a ready or running lab at `now` (3.12, Web table); both can show at once. */
export function labWarnings(lab: HostedLab, now: number): string[] {
  if (lab.state !== 'ready' && lab.state !== 'running') return [];
  const within = (iso: string | null | undefined, ms: number) => {
    const at = iso ? Date.parse(iso) : NaN;
    return !Number.isNaN(at) && at - now <= ms;
  };
  const out: string[] = [];
  if (within(lab.idle_stop_at, IDLE_WARN_MS)) out.push(`Nothing typed for a while. This machine stops at ${clockTime(lab.idle_stop_at ?? null)} unless you type.`);
  if (within(lab.quota_ends_at, QUOTA_WARN_MS)) out.push(`Your hosted hours run out at ${clockTime(lab.quota_ends_at ?? null)}. The machine stops then.`);
  return out;
}

/** "Stops at" on every surface: the earlier of the 90 minute limit and the hours running out. */
export function stopsAt(lab: HostedLab): string | null {
  const times = [lab.expires_at, lab.quota_ends_at].filter((t): t is string => !!t && !Number.isNaN(Date.parse(t)));
  return times.sort((a, b) => Date.parse(a) - Date.parse(b))[0] ?? null;
}
