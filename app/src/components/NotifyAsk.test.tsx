// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { NOTIFY_ASKED_KEY, resetVisit, VISITED_KEY } from '../lib/notifyAsk';
import { resetPushSync } from '../lib/push';
import { useLiveData } from '../lib/stream';
import { SUBSCRIPTIONS_KEY } from '../lib/notifications';
import { NotifyAsk } from './NotifyAsk';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

class FakeES {
  static all: FakeES[] = [];
  readyState = 1;
  onerror: (() => void) | null = null;
  private listeners = new Map<string, ((e: MessageEvent<string>) => void)[]>();
  constructor(readonly url: string) {
    FakeES.all.push(this);
  }
  addEventListener(name: string, fn: (e: MessageEvent<string>) => void) {
    this.listeners.set(name, [...(this.listeners.get(name) ?? []), fn]);
  }
  close() {}
  emit(name: string, data: unknown = {}) {
    for (const fn of this.listeners.get(name) ?? []) fn({ data: JSON.stringify(data) } as MessageEvent<string>);
  }
}

function Page() {
  useLiveData();
  return <NotifyAsk />;
}

let container: HTMLDivElement;
let root: Root;
let permission: NotificationPermission;
let requestPermission: ReturnType<typeof vi.fn>;
let subscribed: number;
let client: QueryClient;

const progress = (count: number | null, item = 'support-l1/perms-03') => ({
  item_id: item,
  state: 'started',
  lab_state: 'running',
  lab: 'local',
  check_count: count,
  last_check_ok: null,
  last_check_at: null,
});
const emitProgress = (count: number | null, item?: string) => act(async () => FakeES.all.at(-1)!.emit('progress', progress(count, item)));
const card = () => container.querySelector('section');
const button = (name: string) => [...container.querySelectorAll('button')].find((b) => b.textContent === name);

async function mount() {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  await act(async () => root.render(<QueryClientProvider client={client}><Page /></QueryClientProvider>));
}

async function settle() {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'], shouldAdvanceTime: true });
  localStorage.clear();
  localStorage.setItem(VISITED_KEY, '1');
  resetVisit();
  resetPushSync();
  FakeES.all = [];
  subscribed = 0;
  permission = 'default';
  requestPermission = vi.fn(async () => {
    permission = 'granted';
    return 'granted' as NotificationPermission;
  });
  const N = vi.fn() as unknown as typeof Notification;
  Object.defineProperty(N, 'permission', { get: () => permission, configurable: true });
  (N as unknown as { requestPermission: unknown }).requestPermission = requestPermission;
  vi.stubGlobal('Notification', N);
  vi.stubGlobal('PushManager', class {});
  vi.stubGlobal('EventSource', FakeES);
  Object.defineProperty(navigator, 'serviceWorker', {
    value: {
      ready: Promise.resolve({
        pushManager: {
          getSubscription: async () => null,
          subscribe: async () => ({ endpoint: 'https://fcm.googleapis.com/x', options: {}, toJSON: () => ({ endpoint: 'https://fcm.googleapis.com/x', keys: { p256dh: 'P', auth: 'A' } }), unsubscribe: async () => true }),
        },
      }),
    },
    configurable: true,
  });
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string, init: RequestInit = {}) => {
      if (path === '/v1/push/key') return Response.json({ public_key: 'AQID' });
      if (path === '/v1/push/subscriptions' && init.method === 'POST') {
        subscribed++;
        return Response.json({ id: 'r1' }, { status: 201 });
      }
      return new Response('', { status: 404 });
    }),
  );
  Object.defineProperty(document, 'visibilityState', { value: 'visible', configurable: true });
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});

afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  Reflect.deleteProperty(navigator, 'serviceWorker');
});

describe('NotifyAsk', () => {
  it('asks the first time check_count rises while the app is visible', async () => {
    await mount();
    await emitProgress(1);
    expect(card()).toBeNull();
    await emitProgress(2);
    expect(card()?.textContent).toContain('Want a ping when it finishes?');
    expect(card()?.textContent).toContain('Only your own checks, new tickets and exams. No streak reminders. Change it any time in Settings.');
    expect(button('Notify me')).toBeTruthy();
    expect(button('No thanks')).toBeTruthy();
  });

  it('does not ask while the count is steady or a count is missing', async () => {
    await mount();
    await emitProgress(2);
    await emitProgress(2);
    await emitProgress(null);
    expect(card()).toBeNull();
  });

  it('never asks on a first visit', async () => {
    localStorage.clear();
    resetVisit();
    await mount();
    await emitProgress(1);
    await emitProgress(2);
    expect(card()).toBeNull();
  });

  it('a first load without any rise still sets the marker, so the next load asks on its first rise', async () => {
    localStorage.clear();
    resetVisit();
    await mount();
    expect(localStorage.getItem(VISITED_KEY)).toBe('1');
    act(() => root.unmount());
    root = createRoot(container);
    resetVisit();
    await mount();
    await emitProgress(1);
    await emitProgress(2);
    expect(card()).not.toBeNull();
  });

  it('does not ask while the app is hidden', async () => {
    Object.defineProperty(document, 'visibilityState', { value: 'hidden', configurable: true });
    await mount();
    await emitProgress(1);
    await emitProgress(2);
    expect(card()).toBeNull();
  });

  it('does not ask once permission is decided, or after it was asked', async () => {
    permission = 'denied';
    await mount();
    await emitProgress(1);
    await emitProgress(2);
    expect(card()).toBeNull();
    permission = 'default';
    localStorage.setItem(NOTIFY_ASKED_KEY, '1');
    await emitProgress(3);
    expect(card()).toBeNull();
  });

  it('Notify me subscribes, hides the card and is never asked again', async () => {
    await mount();
    await emitProgress(1);
    await emitProgress(2);
    await act(async () => button('Notify me')!.click());
    await settle();
    expect(requestPermission).toHaveBeenCalledOnce();
    expect(subscribed).toBe(1);
    expect(card()).toBeNull();
    expect(localStorage.getItem(NOTIFY_ASKED_KEY)).toBe('1');
    await emitProgress(3);
    expect(card()).toBeNull();
  });

  it('refreshes the push subscriptions list after Notify me subscribes, and not after a refusal', async () => {
    await mount();
    const invalidate = vi.spyOn(client, 'invalidateQueries');
    await emitProgress(1);
    await emitProgress(2);
    await act(async () => button('Notify me')!.click());
    await settle();
    expect(invalidate.mock.calls.map((c) => c[0]?.queryKey)).toEqual([SUBSCRIPTIONS_KEY]);
  });

  it('does not refresh the list when permission is refused', async () => {
    requestPermission.mockImplementation(async () => {
      permission = 'denied';
      return 'denied' as NotificationPermission;
    });
    await mount();
    const invalidate = vi.spyOn(client, 'invalidateQueries');
    await emitProgress(1);
    await emitProgress(2);
    await act(async () => button('Notify me')!.click());
    await settle();
    expect(invalidate).not.toHaveBeenCalled();
  });

  it('No thanks closes it for good', async () => {
    await mount();
    await emitProgress(1);
    await emitProgress(2);
    await act(async () => button('No thanks')!.click());
    expect(card()).toBeNull();
    expect(requestPermission).not.toHaveBeenCalled();
    await emitProgress(3);
    expect(card()).toBeNull();
  });

  it('a refused permission says where to turn it on and sends nothing', async () => {
    requestPermission.mockImplementation(async () => {
      permission = 'denied';
      return 'denied' as NotificationPermission;
    });
    await mount();
    await emitProgress(1);
    await emitProgress(2);
    await act(async () => button('Notify me')!.click());
    await settle();
    expect(card()?.textContent).toContain('Notifications are blocked in your browser. Settings explains how to turn them on.');
    expect(subscribed).toBe(0);
    await act(async () => button('Got it')!.click());
    expect(card()).toBeNull();
  });
});
