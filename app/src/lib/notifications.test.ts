// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest';
import { deleteSubscription } from './notifications';

afterEach(() => vi.unstubAllGlobals());

const answer = (status: number) => vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status })));

describe('deleteSubscription', () => {
  it('is ok and not gone on 204', async () => {
    answer(204);
    expect(await deleteSubscription('s1')).toEqual({ ok: true, gone: false });
  });

  it('is ok and gone on 404', async () => {
    answer(404);
    expect(await deleteSubscription('s1')).toEqual({ ok: true, gone: true });
  });

  it('fails on 429', async () => {
    answer(429);
    expect(await deleteSubscription('s1')).toEqual({ ok: false, reason: 'rate_limited' });
  });
});
