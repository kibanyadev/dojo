import { afterEach, describe, expect, it, vi } from 'vitest';
import { announcement, clockTime, endedOutcome, failedOutcome, fetchLab, labProgress, startLab, stopLab, type HostedLab, type StepState } from './lab';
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
