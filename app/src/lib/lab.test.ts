import { afterEach, describe, expect, it, vi } from 'vitest';
import { announcement, clockTime, endedOutcome, failedOutcome, fetchLab, hoursLeftText, hoursLine, hoursUsedText, labProgress, labWarnings, startLab, stopLab, stopsAt, type HostedLab, type StepState } from './lab';
import type { Quota } from './me';
import { resetReadBlock } from './read';

function lab(over: Partial<HostedLab> = {}, steps: [StepState, StepState, StepState, StepState] = ['done', 'done', 'active', 'waiting']): HostedLab {
  const ids = ['machine', 'boot', 'setup', 'key'] as const;
  return {
    id: 'l1',
    item_id: 'support-l1/perms-03',
    item_title: 'Fix the permissions',
    state: 'preparing',
    queue_position: null,
    from_pool: true,
    steps: ids.map((id, i) => ({ id, state: steps[i]! })),
    created_at: '2026-12-01T10:00:00Z',
    ready_at: null,
    expires_at: null,
    ended_at: null,
    end_reason: null,
    ...over,
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
  resetReadBlock();
});

describe('labProgress', () => {
  it('counts a done step as one, the active one as half, and ignores a skipped one', () => {
    expect(labProgress(lab())).toBe(63);
    expect(labProgress(lab({}, ['waiting', 'waiting', 'waiting', 'waiting']))).toBe(0);
    expect(labProgress(lab({}, ['done', 'done', 'done', 'skipped']))).toBe(100);
    expect(labProgress(lab({ state: 'ready' }, ['done', 'done', 'done', 'done']))).toBe(100);
  });
});

describe('announcement', () => {
  it('names the step, the place in line and each outcome', () => {
    expect(announcement(null)).toBe('');
    expect(announcement(lab())).toBe('Step 3 of 4: Breaking the server (on purpose).');
    expect(announcement(lab({}, ['done', 'done', 'done', 'skipped']))).toBe('Preparing your machine.');
    expect(announcement(lab({ state: 'queued', queue_position: 3 }))).toBe('All hosted machines are busy. You are number 3 in line.');
    expect(announcement(lab({ state: 'ready' }))).toBe('Your machine is ready.');
    expect(announcement(lab({ state: 'failed', end_reason: 'queue_timeout' }))).toBe('No machine freed up in 30 minutes.');
    expect(announcement(lab({ state: 'ended' }))).toBe('Your machine has stopped.');
  });
});

describe('outcomes', () => {
  it('words each failure reason, and only a setup failure is reportable', () => {
    expect(failedOutcome('setup')).toMatchObject({ title: "This ticket's setup failed on our side.", reportable: true });
    expect(failedOutcome('start_failed')).toMatchObject({ title: 'The machine did not start.', reportable: false });
    expect(failedOutcome('lost').title).toBe('The machine did not start.');
    expect(failedOutcome('queue_timeout').title).toBe('No machine freed up in 30 minutes.');
    expect(failedOutcome(null).title).toBe('The machine did not start.');
    expect(endedOutcome('expired').detail).toContain('90 minute limit');
    expect(endedOutcome('stopped').detail).toBe('Your work in the repo is safe.');
  });
});

describe('clockTime', () => {
  it('formats HH:MM in 24 hours and is empty for nothing', () => {
    expect(clockTime('2026-12-01T14:32:00Z')).toMatch(/^\d{2}:\d{2}$/);
    expect(clockTime(null)).toBe('');
    expect(clockTime('nope')).toBe('');
  });
});

describe('the lab routes', () => {
  const answer = (status: number, body?: unknown) => vi.stubGlobal('fetch', vi.fn(async () => (body === undefined ? new Response(null, { status }) : Response.json(body, { status }))));

  it('reads the current lab, null when there is none and when the API has no runner (404)', async () => {
    answer(200, { lab: lab() });
    expect((await fetchLab())?.id).toBe('l1');
    answer(200, { lab: null });
    expect(await fetchLab()).toBeNull();
    answer(404, { error: 'not_found' });
    expect(await fetchLab()).toBeNull();
    answer(500, {});
    await expect(fetchLab()).rejects.toThrow();
  });

  it('starts a lab with the item id alone and maps every refusal', async () => {
    const f = vi.fn(async () => Response.json({ lab: lab() }, { status: 202 }));
    vi.stubGlobal('fetch', f);
    expect(await startLab('support-l1/perms-03')).toMatchObject({ ok: true });
    const [url, init] = f.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('/v1/labs');
    expect(init.method).toBe('POST');
    expect(JSON.parse(init.body as string)).toEqual({ item_id: 'support-l1/perms-03' });
    answer(200, { lab: lab() });
    expect(await startLab('x/y')).toMatchObject({ ok: true });
    answer(409, { error: 'lab_open', item_id: 'a/b' });
    expect(await startLab('x/y')).toEqual({ ok: false, reason: 'lab_open' });
    answer(403, { error: 'hosted_closed' });
    expect(await startLab('x/y')).toEqual({ ok: false, reason: 'closed' });
    answer(403, { error: 'account_suspended' });
    expect(await startLab('x/y')).toEqual({ ok: false, reason: 'suspended' });
    answer(401, {});
    expect(await startLab('x/y')).toEqual({ ok: false, reason: 'signed_out' });
    answer(403, { error: 'hours_used', resets_at: '2027-02-01T00:00:00Z' });
    expect(await startLab('x/y')).toEqual({ ok: false, reason: 'hours_used' });
    answer(404, {});
    expect(await startLab('x/y')).toEqual({ ok: false, reason: 'not_found' });
    answer(429, {});
    expect(await startLab('x/y')).toEqual({ ok: false, reason: 'rate_limited' });
    vi.stubGlobal('fetch', vi.fn(async () => Promise.reject(new TypeError('offline'))));
    expect(await startLab('x/y')).toEqual({ ok: false, reason: 'failed' });
  });

  it('stops with DELETE: 202 carries the lab, 204 means nothing was active', async () => {
    const f = vi.fn(async () => Response.json({ lab: lab({ state: 'stopping' }) }, { status: 202 }));
    vi.stubGlobal('fetch', f);
    expect(await stopLab()).toMatchObject({ ok: true, lab: { state: 'stopping' } });
    expect((f.mock.calls[0] as unknown as [string, RequestInit])[1].method).toBe('DELETE');
    answer(204);
    expect(await stopLab()).toEqual({ ok: true, lab: null });
    answer(401, {});
    expect(await stopLab()).toEqual({ ok: false, reason: 'signed_out' });
    answer(500, {});
    expect(await stopLab()).toEqual({ ok: false, reason: 'failed' });
  });
});

const quota = (over: Partial<Quota> = {}): Quota => ({ plan: 'free', month: '2027-01', used_s: 12000, allowance_s: 36000, left_s: 24000, state: 'ok', resets_at: '2027-02-01T00:00:00Z', ...over });

describe('hours', () => {
  it('words the time left', () => {
    expect(hoursLeftText(24000)).toBe('6 h 40 min');
    expect(hoursLeftText(2700)).toBe('45 min');
    expect(hoursLeftText(36000)).toBe('10 h');
    expect(hoursLeftText(0)).toBe('0 min');
  });

  it('shows the hours line in its three states', () => {
    expect(hoursLine(quota())).toBe('Hosted hours left this month: 6 h 40 min.');
    expect(hoursLine(quota({ state: 'low', left_s: 5400 }))).toBe('Hosted hours left this month: 1 h 30 min. They are running low.');
    expect(hoursLine(quota({ state: 'out', left_s: 0 }))).toBe('You have used your hosted hours for January. They reset on 1 February. Local labs on your own computer have no limit.');
  });

  it('falls back to a generic month when the quota is unknown', () => {
    expect(hoursUsedText()).toBe('You have used your hosted hours for this month. Local labs on your own computer have no limit.');
  });
});

describe('endings and warnings', () => {
  it('words idle and quota endings', () => {
    expect(endedOutcome('idle').detail).toBe('It stopped after 15 minutes without typing. Your work in the repo is safe.');
    expect(endedOutcome('quota', quota()).detail).toBe('You have used your hosted hours for January. They reset on 1 February. Local labs on your own computer have no limit. Your work in the repo is safe.');
    expect(endedOutcome('idle').title).toBe('Your machine has stopped.');
  });

  it('warns 3 minutes before idle and 10 before the hours run out, and not earlier', () => {
    const l = lab({ state: 'running', idle_stop_at: '2027-01-20T14:47:00Z', quota_ends_at: '2027-01-20T14:40:00Z' });
    const at = (hhmm: string) => Date.parse(`2027-01-20T${hhmm}:00Z`);
    expect(labWarnings(l, at('14:29'))).toEqual([]);
    expect(labWarnings(l, at('14:30'))).toEqual([expect.stringMatching(/^Your hosted hours run out at \d\d:\d\d\. The machine stops then\.$/)]);
    expect(labWarnings(l, at('14:44'))).toHaveLength(2);
    expect(labWarnings(l, at('14:44'))[0]).toMatch(/^Nothing typed for a while\. This machine stops at \d\d:\d\d unless you type\.$/);
  });

  it('warns only while the lab is up', () => {
    expect(labWarnings(lab({ state: 'ended', idle_stop_at: '2027-01-20T14:47:00Z' }), Date.parse('2027-01-20T14:46:00Z'))).toEqual([]);
  });

  it('stops at the earlier of the limit and the hours', () => {
    expect(stopsAt(lab({ expires_at: '2027-01-20T15:00:00Z', quota_ends_at: '2027-01-20T14:40:00Z' }))).toBe('2027-01-20T14:40:00Z');
    expect(stopsAt(lab({ expires_at: '2027-01-20T14:32:00Z', quota_ends_at: null }))).toBe('2027-01-20T14:32:00Z');
    expect(stopsAt(lab())).toBeNull();
  });

  it('announces a running lab like a ready one', () => {
    expect(announcement(lab({ state: 'running' }))).toBe('Your machine is ready.');
  });
});
