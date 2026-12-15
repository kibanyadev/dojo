// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest';

const calls: string[] = [];
let rowId: string | null = 'row-1';
let deleteFails = false;
let unsubscribeFails = false;
let deleteHangs = false;
let deleteSignal: AbortSignal | undefined;

vi.mock('./pwa', () => ({ clearDataCache: vi.fn(async () => undefined) }));
vi.mock('./push', () => ({
  resubscribeIfStale: vi.fn(),
  thisBrowserRowId: vi.fn(async () => rowId),
  unsubscribeThisBrowser: vi.fn(async () => {
    calls.push('unsubscribe');
    if (unsubscribeFails) throw new Error('boom');
  }),
}));
vi.mock('./notifications', () => ({
  SUBSCRIPTIONS_KEY: ['subs'],
  deleteSubscription: vi.fn(async (id: string, signal?: AbortSignal) => {
    calls.push(`delete:${id}`);
    deleteSignal = signal;
    if (deleteHangs) await new Promise(() => undefined);
    if (deleteFails) throw new Error('offline');
    return { ok: true, gone: false };
  }),
}));

import { PUSH_DROP_MS, signOut } from '../components/AppFrame';

afterEach(() => {
  calls.length = 0;
  rowId = 'row-1';
  deleteFails = false;
  unsubscribeFails = false;
  deleteHangs = false;
  deleteSignal = undefined;
  vi.unstubAllGlobals();
});

const stubLogout = () =>
  vi.stubGlobal(
    'fetch',
    vi.fn(async () => {
      calls.push('logout');
      return new Response(null, { status: 204 });
    }),
  );

describe('sign-out drops this browser push subscription', () => {
  it('deletes the row and unsubscribes before the session ends', async () => {
    stubLogout();
    expect(await signOut()).toBe(true);
    expect(calls).toEqual(['delete:row-1', 'unsubscribe', 'logout']);
  });

  it('skips the row delete when this browser has no known row, still unsubscribes', async () => {
    rowId = null;
    stubLogout();
    expect(await signOut()).toBe(true);
    expect(calls).toEqual(['unsubscribe', 'logout']);
  });

  it('still signs out when the row delete or the unsubscribe fails', async () => {
    deleteFails = true;
    unsubscribeFails = true;
    stubLogout();
    expect(await signOut()).toBe(true);
    expect(calls).toEqual(['delete:row-1', 'unsubscribe', 'logout']);
  });
});

describe('sign-out stays bounded', () => {
  it('logs out within the bound when the push cleanup never settles', async () => {
    vi.useFakeTimers();
    try {
      rowId = 'row-1';
      deleteHangs = true;
      stubLogout();
      const done = signOut();
      await vi.advanceTimersByTimeAsync(PUSH_DROP_MS - 1);
      expect(calls).not.toContain('logout');
      await vi.advanceTimersByTimeAsync(1);
      expect(await done).toBe(true);
      expect(calls).toContain('logout');
      expect(deleteSignal?.aborted).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });
});
