import { useQuery } from '@tanstack/react-query';
import { apiFetch } from './api';
import { getJSON, retry } from './read';
import { errorCode } from './settings';

export interface RecordEntry {
  kind: 'role' | 'item';
  ref: string;
  title: string;
  passed_at: string;
  label: 'verified' | 'practice';
  /** Only on the learner's own view. */
  shown?: boolean;
}

export interface RecordView {
  shared: boolean;
  name: string | null;
  entries: RecordEntry[];
}

/** GET /v1/records/{token}: `name` is absent unless the learner set one (R69). */
export interface PublicRecord {
  name?: string;
  entries: RecordEntry[];
}

export const RECORD_KEY = ['record'] as const;
export const useRecord = () => useQuery({ queryKey: RECORD_KEY, queryFn: () => getJSON<RecordView>('/v1/record'), retry, staleTime: 60_000 });

export const NAME_MAX = 40;
export type NameRule = 'too_long' | 'control_character' | 'line_break';

export const NAME_MESSAGES: Record<NameRule | 'failed', string> = {
  too_long: `Use ${NAME_MAX} characters or fewer.`,
  control_character: 'Remove hidden or control characters.',
  line_break: 'Use a single line.',
  failed: 'Could not save. Please try again.',
};

const LINE_BREAK = /[\n\r\u0085\u2028\u2029]/u;
const HIDDEN = /[\p{Cc}\p{Cf}]/u;

/** The first R69 rule a name breaks, or null. The API enforces the same rules; this only answers sooner. */
export function nameProblem(raw: string): NameRule | null {
  const s = raw.normalize('NFC').trim();
  if (LINE_BREAK.test(s)) return 'line_break';
  for (const c of s) if (HIDDEN.test(c) && c !== '‌' && c !== '‍') return 'control_character';
  return [...s].length > NAME_MAX ? 'too_long' : null;
}

export type NameResult = { ok: true; name: string | null } | { ok: false; reason: NameRule | 'failed' };

/** PUT /v1/record/name: a blank string clears the name. */
export async function putName(name: string): Promise<NameResult> {
  let res: Response;
  try {
    res = await apiFetch('/v1/record/name', { method: 'PUT', body: JSON.stringify({ name }) });
  } catch {
    return { ok: false, reason: 'failed' };
  }
  if (res.ok) {
    const body = (await res.json().catch(() => null)) as { name?: string | null } | null;
    return { ok: true, name: body?.name ?? null };
  }
  if (res.status === 400) {
    const body = (await res.clone().json().catch(() => null)) as { rule?: string } | null;
    if (body?.rule === 'too_long' || body?.rule === 'control_character' || body?.rule === 'line_break') return { ok: false, reason: body.rule };
  }
  return { ok: false, reason: 'failed' };
}

export type ShareResult = { ok: true; shared: boolean; url: string | null } | { ok: false };

/** PUT /v1/record/share: on, regenerate or off. The url is only present when a new link was made. */
export async function putShare(body: { shared: boolean } | { regenerate: true }): Promise<ShareResult> {
  try {
    const res = await apiFetch('/v1/record/share', { method: 'PUT', body: JSON.stringify(body) });
    if (!res.ok) return { ok: false };
    const out = (await res.json()) as { shared: boolean; url?: string };
    return { ok: true, shared: out.shared, url: out.url ?? null };
  } catch {
    return { ok: false };
  }
}

/** PUT /v1/record/items/{ref}: show or hide one passed practice item. */
export async function putItemShown(ref: string, shown: boolean): Promise<boolean> {
  const path = ref.split('/').map(encodeURIComponent).join('/');
  try {
    return (await apiFetch(`/v1/record/items/${path}`, { method: 'PUT', body: JSON.stringify({ shown }) })).ok;
  } catch {
    return false;
  }
}

export type PublicResult = { ok: true; record: PublicRecord } | { ok: false; reason: 'not_shared' | 'failed' };

/** The public read: no session, no referrer, and the token only ever in this one URL. */
export async function fetchPublicRecord(token: string): Promise<PublicResult> {
  try {
    const res = await fetch(`/v1/records/${encodeURIComponent(token)}`, { credentials: 'omit', referrerPolicy: 'no-referrer' });
    if (res.ok) return { ok: true, record: (await res.json()) as PublicRecord };
    if (res.status === 404 && (await errorCode(res)) === 'not_found') return { ok: false, reason: 'not_shared' };
  } catch {
    // falls through to failed
  }
  return { ok: false, reason: 'failed' };
}

export interface ExamRulesLite {
  role: string;
  test_out_allowed: boolean;
  passed: boolean;
}

/** GET /v1/exams/{role}: only what Test out needs (R1, S1); its reads are the exam rules page's own. */
export const useTestOut = (role: string) =>
  useQuery({ queryKey: ['test-out', role], queryFn: () => getJSON<ExamRulesLite>(`/v1/exams/${role}`), retry, staleTime: 60_000 });

/** Test out is offered where the exam allows it and the role is not passed yet. */
export const canTestOut = (r: ExamRulesLite | undefined): boolean => !!r && r.test_out_allowed && !r.passed;
