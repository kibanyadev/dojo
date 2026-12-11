// @vitest-environment jsdom
import { act, useEffect } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { SaveResult } from './exam';
import { MIN_GAP_MS, useAnswers, type AnswerOptions } from './useAnswers';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const save = vi.fn<(item: string, body: string, keepalive?: boolean) => Promise<SaveResult>>();
vi.mock('./exam', () => ({ saveAnswer: (item: string, body: string, keepalive?: boolean) => save(item, body, keepalive) }));

const ok: SaveResult = { ok: true, saved_at: '2026-12-05T10:00:00Z' };
const probe = { api: undefined as unknown as ReturnType<typeof useAnswers> };
const api = new Proxy(probe, { get: (t, k) => Reflect.get(t.api, k) }) as unknown as ReturnType<typeof useAnswers>;
let root: Root;
let opts: AnswerOptions;
const onStopped = vi.fn();
const onSignedOut = vi.fn();

function Probe({ paused }: { paused: boolean }) {
  const result = useAnswers({ a: { body: '' }, b: { body: '' }, c: { body: '' }, d: { body: '' }, e: { body: '' } }, { ...opts, paused });
  useEffect(() => {
    probe.api = result;
  });
  return null;
}
const render = (paused = false) => act(async () => root.render(<Probe paused={paused} />));
const tick = (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));
const type = (code: string, text: string) => act(async () => api.change(code, text));
const bodies = (code: string) => save.mock.calls.filter((c) => c[0] === code).map((c) => c[1]);

beforeEach(() => {
  vi.useFakeTimers();
  save.mockReset();
  save.mockResolvedValue(ok);
  onStopped.mockReset();
  onSignedOut.mockReset();
  opts = { paused: false, onStopped, onSignedOut };
  root = createRoot(document.createElement('div'));
});
afterEach(async () => {
  await act(async () => root.unmount());
  vi.useRealTimers();
});

describe('maxBytes', () => {
  it('never sends a box over the bound and sends it again once it fits', async () => {
    opts = { ...opts, maxBytes: 6 };
    await render();
    await type('a', '世世世');
    expect(api.tooLong('a')).toBe(true);
    await tick(15000);
    await act(async () => void (await api.flush('a')));
    expect(save).not.toHaveBeenCalled();
    await type('a', '世世');
    expect(api.tooLong('a')).toBe(false);
    await tick(2000);
    expect(bodies('a')).toEqual(['世世']);
  });
});

describe('pause', () => {
  it('flushes a pending draft before the pause and takes edits again after resume', async () => {
    await render();
    await type('a', 'half an answer');
    let flushed = false;
    await act(async () => {
      await api.flushAll();
      flushed = true;
    });
    expect(flushed).toBe(true);
    expect(bodies('a')).toEqual(['half an answer']);
    await render(true);
    await type('a', 'typed while paused');
    await tick(5000);
    expect(bodies('a')).toEqual(['half an answer']);
    await render(false);
    expect(api.stopped).toBe(false);
    await tick(0);
    expect(bodies('a')).toEqual(['half an answer', 'typed while paused']);
  });

  it('stops the debounce timers while paused', async () => {
    await render();
    await type('a', 'draft');
    await render(true);
    await tick(10000);
    expect(save).not.toHaveBeenCalled();
  });

  it('does not stay locked after a 409 that arrived with the pause', async () => {
    save.mockResolvedValueOnce({ ok: false, reason: 'not_running' });
    await render();
    await type('a', 'draft');
    await tick(2000);
    expect(api.stopped).toBe(true);
    expect(onStopped).toHaveBeenCalledTimes(1);
    await render(true);
    expect(api.stopped).toBe(true);
    await render(false);
    expect(api.stopped).toBe(false);
    await tick(0);
    expect(bodies('a')).toEqual(['draft', 'draft']);
  });
});

describe('rate', () => {
  it('never saves a box twice inside the minimum gap, however long the typing goes on', async () => {
    await render();
    const starts: number[] = [];
    save.mockImplementation(async () => {
      starts.push(Date.now());
      return ok;
    });
    for (let i = 0; i < 600; i++) {
      await type('a', `text ${i}`);
      await tick(100);
    }
    expect(starts.length).toBeGreaterThan(0);
    starts.slice(1).forEach((t, i) => expect(t - starts[i]!).toBeGreaterThanOrEqual(MIN_GAP_MS));
    expect(starts.length).toBeLessThanOrEqual(30);
  });

  it('re-arms the debounce after a save instead of chaining the next one', async () => {
    await render();
    await type('a', 'one');
    await tick(2000);
    await type('a', 'two');
    expect(bodies('a')).toEqual(['one']);
    await tick(1900);
    expect(bodies('a')).toEqual(['one']);
    await tick(200);
    expect(bodies('a')).toEqual(['one', 'two']);
  });

  it('keeps all boxes together under 60 saves a minute', async () => {
    await render();
    for (let i = 0; i < 20; i++) {
      for (const code of ['a', 'b', 'c', 'd', 'e']) await type(code, `t${i}`);
      await tick(3000);
    }
    expect(save.mock.calls.length).toBeGreaterThan(30);
    expect(save.mock.calls.length).toBeLessThanOrEqual(70);
  });
});

describe('failures', () => {
  it('stops on signed_out and reports it', async () => {
    save.mockResolvedValue({ ok: false, reason: 'signed_out' });
    await render();
    await type('a', 'draft');
    await tick(2000);
    await tick(120000);
    expect(save).toHaveBeenCalledTimes(1);
    expect(onSignedOut).toHaveBeenCalledTimes(1);
  });

  it('backs off on server errors up to a minute', async () => {
    save.mockResolvedValue({ ok: false, reason: 'failed' });
    await render();
    await type('a', 'draft');
    await tick(2000);
    expect(save).toHaveBeenCalledTimes(1);
    await tick(4900);
    expect(save).toHaveBeenCalledTimes(1);
    await tick(200);
    expect(save).toHaveBeenCalledTimes(2);
    await tick(10000);
    expect(save).toHaveBeenCalledTimes(3);
    await tick(20000 + 40000);
    expect(save).toHaveBeenCalledTimes(5);
    await tick(60000);
    expect(save).toHaveBeenCalledTimes(6);
  });

  it('treats a 404 as final for that box only', async () => {
    save.mockImplementation(async (item) => (item === 'a' ? { ok: false, reason: 'not_found' } : ok));
    await render();
    await type('a', 'draft');
    await type('b', 'other');
    await tick(2000);
    await tick(120000);
    expect(bodies('a')).toHaveLength(1);
    expect(bodies('b')).toEqual(['other']);
    expect(api.state('a')).toBe('rejected');
  });
});

describe('leaving the page', () => {
  it('flushes every draft on pagehide with keepalive', async () => {
    await render();
    await type('a', 'one');
    await type('b', 'two');
    await act(async () => void window.dispatchEvent(new Event('pagehide')));
    expect(save).toHaveBeenCalledWith('a', 'one', true);
    expect(save).toHaveBeenCalledWith('b', 'two', true);
  });

  it.each([['server error', { ok: false, reason: 'failed' } as SaveResult, 5000], ['rate limit', { ok: false, reason: 'rate_limited' } as SaveResult, 15000]])('does not resend on unload inside the backoff after a %s', async (_n, failure, backoff) => {
    save.mockResolvedValueOnce(failure);
    await render();
    await type('a', 'draft');
    await tick(2000);
    expect(save).toHaveBeenCalledTimes(1);
    await act(async () => void window.dispatchEvent(new Event('pagehide')));
    await act(async () => void window.dispatchEvent(new Event('pagehide')));
    expect(save).toHaveBeenCalledTimes(1);
    await tick(backoff);
    await act(async () => void window.dispatchEvent(new Event('pagehide')));
    expect(save.mock.calls.some((c) => c[2] === true)).toBe(true);
  });

  it('lets an unload save overtake a timed save in flight, and only the newest result counts', async () => {
    const slow: { done: (r: SaveResult) => void } = { done: () => {} };
    save.mockImplementationOnce(() => new Promise<SaveResult>((r) => (slow.done = r)));
    await render();
    await type('a', 'one');
    await tick(2000);
    await type('a', 'two');
    await act(async () => void window.dispatchEvent(new Event('pagehide')));
    expect(save.mock.calls.map((c) => [c[1], c[2]])).toEqual([['one', false], ['two', true]]);
    await act(async () => slow.done({ ok: true, saved_at: '2026-12-05T10:00:01Z' }));
    expect(api.state('a')).toBe('saved');
    expect(api.savedAt('a')).toBe(ok.saved_at);
    await tick(20000);
    expect(bodies('a')).toEqual(['one', 'two']);
  });

  it('flushes when the tab goes hidden and skips keepalive for a body over the limit', async () => {
    await render();
    await type('a', 'x'.repeat(70000));
    Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'hidden' });
    await act(async () => void document.dispatchEvent(new Event('visibilitychange')));
    Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'visible' });
    expect(save).toHaveBeenCalledWith('a', 'x'.repeat(70000), false);
  });
});
