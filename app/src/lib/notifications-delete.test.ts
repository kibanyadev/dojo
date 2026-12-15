// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest';
import { deleteSubscription } from './notifications';
import { CSRF_HEADER } from './api';

afterEach(() => vi.unstubAllGlobals());

describe('deleteSubscription request', () => {
  it('sends DELETE with the CSRF header and the abort signal', async () => {
    const fetchMock = vi.fn(async () => new Response(null, { status: 204 }));
    vi.stubGlobal('fetch', fetchMock);
    const ctrl = new AbortController();
    expect(await deleteSubscription('row 1', ctrl.signal)).toEqual({ ok: true, gone: false });
    const [path, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(path).toBe('/v1/push/subscriptions/row%201');
    expect(init.method).toBe('DELETE');
    expect(new Headers(init.headers).get(CSRF_HEADER)).toBe('1');
    expect(init.signal).toBe(ctrl.signal);
  });
});
