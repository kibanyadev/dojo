// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { SUBSCRIPTIONS_KEY } from '../lib/notifications';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { routes } from '../routes';
import { enablePush, thisBrowserRowId, unsubscribeThisBrowser } from '../lib/push';
import { RATE_RETRY_MS, SAVE_DEBOUNCE_MS } from './Notifications';

vi.mock('../lib/push', async (orig) => ({ ...(await orig<typeof import('../lib/push')>()), enablePush: vi.fn(), unsubscribeThisBrowser: vi.fn(async () => {}), thisBrowserRowId: vi.fn(async () => null) }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const me = { id: '1', username: 'irene', github_login: 'irene-gh', email: null, language: 'en', usage_stats: true, analytics_consent: null };

const prefs = () => ({
  time_zone: 'Europe/Madrid',
  quiet_hours: { from: '22:00', to: '08:00' },
  prefs: [
    { kind: 'check', push: true, email: null },
    { kind: 'story', push: true, email: null },
    { kind: 'role_passed', push: true, email: true },
    { kind: 'exam', push: true, email: null },
    { kind: 'weekly', push: null, email: true },
    { kind: 'news', push: null, email: false },
  ],
});
const phone = { id: 's1', device_label: 'Safari on iPhone', created_at: '2026-11-20T10:00:00Z', last_success_at: null };

type Call = { url: string; method: string; body: string | null };
let container: HTMLDivElement;
let root: Root;
let calls: Call[];
let state: ReturnType<typeof prefs>;
let subs: object[];
let putStatus: number[];
let gone: Set<string>;
let router: ReturnType<typeof createMemoryRouter>;

function stubApi() {
  calls = [];
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init: RequestInit = {}) => {
      const method = (init.method ?? 'GET').toUpperCase();
      calls.push({ url, method, body: typeof init.body === 'string' ? init.body : null });
      if (url === '/v1/me') return Response.json(me);
      if (url === '/v1/me/notifications' && method === 'GET') return Response.json(state);
      if (url === '/v1/me/notifications' && method === 'PUT') {
        const status = putStatus.shift() ?? 200;
        if (status !== 200) return Response.json({ error: status === 429 ? 'rate_limited' : 'x' }, { status });
        for (const e of JSON.parse(init.body as string).prefs as { kind: string; push?: boolean; email?: boolean }[]) {
          const p = state.prefs.find((x) => x.kind === e.kind)!;
          if (e.push !== undefined) p.push = e.push;
          if (e.email !== undefined) p.email = e.email;
        }
        return Response.json(state);
      }
      if (url === '/v1/push/subscriptions' && method === 'GET') return Response.json({ subscriptions: subs });
      if (url.startsWith('/v1/push/subscriptions/') && method === 'DELETE') {
        const id = url.split('/').pop()!;
        subs = subs.filter((x) => (x as { id: string }).id !== id);
        return new Response(null, { status: gone.has(id) ? 404 : 204 });
      }
      return Response.json({ error: 'x' }, { status: 500 });
    }),
  );
}

async function settle() {
  for (let i = 0; i < 4; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
}

async function mount(client = new QueryClient()) {
  router = createMemoryRouter(routes, { initialEntries: ['/settings/notifications'] });
  await act(async () => {
    root.render(
      <QueryClientProvider client={client}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
  });
  await settle();
}

beforeEach(() => {
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
  state = prefs();
  subs = [phone];
  putStatus = [];
  gone = new Set();
  vi.stubGlobal('Notification', { permission: 'granted' });
  stubApi();
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

const text = () => container.textContent ?? '';
const sw = (label: string) => [...container.querySelectorAll<HTMLInputElement>('input[role=switch]')].find((i) => i.closest('label')?.textContent?.startsWith(label))!;
const flip = async (el: HTMLInputElement) => {
  await act(async () => el.click());
};
const puts = () => calls.filter((c) => c.method === 'PUT');

describe('S3 render', () => {
  it('draws the canvas rows from GET, push card then email card, with the nav tab current', async () => {
    await mount();
    expect(container.querySelector('nav a[aria-current=page]')?.textContent).toBe('Notifications');
    const headings = [...container.querySelectorAll('section[aria-labelledby^=notif] h2')].map((h) => h.textContent);
    expect(headings).toEqual(['On this phone', 'Email']);
    const labels = [...container.querySelectorAll('label')].map((l) => l.querySelector('span span')?.textContent);
    expect(labels).toEqual(['dojo check results', 'Role passed', 'Role exams', 'Story tickets', 'Role passed', 'Weekly summary', 'Product news']);
    expect(text()).toContain('Push notifications from the installed app. Safari on iPhone.');
    expect(text()).toContain('Pass or fail, as soon as the lab finishes');
    expect(text()).toContain('We never send streak guilt or "you have not practiced" emails. If you stop, we stay quiet.');
    expect(sw('dojo check results').getAttribute('aria-checked')).toBe('true');
    expect(sw('Product news').getAttribute('aria-checked')).toBe('false');
  });

  it('renders a channel that does not apply as absent: no email row for check, no push row for weekly', async () => {
    await mount();
    expect(container.querySelectorAll('input[role=switch]')).toHaveLength(7);
    expect(text()).not.toContain('New story moment');
    const email = container.querySelector('section[aria-labelledby="notif-email"]')!;
    expect(email.textContent).not.toContain('dojo check results');
    const push = container.querySelector('section[aria-labelledby="notif-phone"]')!;
    expect(push.textContent).not.toContain('Weekly summary');
  });

  it('shows an error with Retry when the preferences cannot load', async () => {
    vi.stubGlobal('fetch', vi.fn(async (url: string) => (url === '/v1/me' ? Response.json(me) : Response.json({ error: 'x' }, { status: 500 }))));
    await mount();
    expect(container.querySelector('[role=alert]')?.textContent).toContain('Could not save');
    expect(container.querySelector('[role=alert] button')?.textContent).toBe('Retry');
  });
});

describe('S3 saving', () => {
  it('batches several toggles into one PUT with only the changed kinds, after the pause', async () => {
    await mount();
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    await flip(sw('dojo check results'));
    await flip(sw('Story tickets'));
    await flip(sw('Weekly summary'));
    await flip(sw('Story tickets'));
    expect(puts()).toHaveLength(0);
    expect(sw('dojo check results').getAttribute('aria-checked')).toBe('false');
    await act(async () => void vi.advanceTimersByTime(SAVE_DEBOUNCE_MS + 1));
    await vi.waitFor(() => expect(puts()).toHaveLength(1));
    expect(JSON.parse(puts()[0]!.body!)).toEqual({ prefs: [{ kind: 'check', push: false }, { kind: 'story', push: true }, { kind: 'weekly', email: false }] });
    expect(puts()[0]!.body).not.toContain('news');
    await vi.waitFor(() => expect(text()).toContain('Saved.'));
    expect([...container.querySelectorAll('p[role=status][aria-live=polite]')].some((p) => p.textContent === 'Saved.')).toBe(true);
  });

  it('flushes on unmount, so leaving the page does not lose a change', async () => {
    await mount();
    await flip(sw('Product news'));
    expect(puts()).toHaveLength(0);
    act(() => root.unmount());
    root = createRoot(container);
    await settle();
    expect(puts()).toHaveLength(1);
    expect(JSON.parse(puts()[0]!.body!)).toEqual({ prefs: [{ kind: 'news', email: true }] });
  });

  it('on 429 says so with the shared copy, keeps the change and sends it again after the wait', async () => {
    putStatus = [429];
    await mount();
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    await flip(sw('Role exams'));
    await act(async () => void vi.advanceTimersByTime(SAVE_DEBOUNCE_MS + 1));
    await vi.waitFor(() => expect(text()).toContain('Too many requests. Waiting a moment before trying again.'));
    expect(sw('Role exams').getAttribute('aria-checked')).toBe('false');
    await act(async () => void vi.advanceTimersByTime(RATE_RETRY_MS + 1));
    await vi.waitFor(() => expect(puts()).toHaveLength(2));
    expect(puts()[1]!.body).toBe(puts()[0]!.body);
    await vi.waitFor(() => expect(text()).toContain('Saved.'));
  });

  it('holds every send during the 429 wait, whatever the learner does', async () => {
    putStatus = [429];
    await mount();
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    await flip(sw('Role exams'));
    await act(async () => void vi.advanceTimersByTime(SAVE_DEBOUNCE_MS + 1));
    await vi.waitFor(() => expect(puts()).toHaveLength(1));
    await flip(sw('Weekly summary'));
    await act(async () => void vi.advanceTimersByTime(SAVE_DEBOUNCE_MS + 1));
    expect(puts()).toHaveLength(1);
    await act(async () => void vi.advanceTimersByTime(RATE_RETRY_MS));
    await vi.waitFor(() => expect(puts()).toHaveLength(2));
    expect(JSON.parse(puts()[1]!.body!).prefs).toHaveLength(2);
  });

  it('reverts the switch and shows the error when the save fails', async () => {
    putStatus = [500];
    await mount();
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    await flip(sw('Role exams'));
    await act(async () => void vi.advanceTimersByTime(SAVE_DEBOUNCE_MS + 1));
    await vi.waitFor(() => expect(text()).toContain('Could not save. Please try again.'));
    expect(sw('Role exams').getAttribute('aria-checked')).toBe('true');
  });

  it('toggles from the keyboard: a switch is a labeled checkbox with role=switch', async () => {
    await mount();
    const el = sw('Weekly summary');
    expect(el.type).toBe('checkbox');
    expect(el.closest('label')?.textContent).toContain('Weekly summary');
    expect(el.getAttribute('aria-describedby')).toBeTruthy();
  });
});

describe('S3 On this phone', () => {
  it('Turn off on this phone deletes the subscription, then refetches the list', async () => {
    await mount();
    const off = [...container.querySelectorAll('button')].find((b) => b.textContent === 'Turn off on this phone')!;
    await act(async () => off.click());
    await settle();
    expect(calls.some((c) => c.method === 'DELETE' && c.url === '/v1/push/subscriptions/s1')).toBe(true);
    const deleteAt = calls.findIndex((c) => c.method === 'DELETE');
    expect(calls.slice(deleteAt).some((c) => c.method === 'GET' && c.url === '/v1/push/subscriptions')).toBe(true);
    expect([...container.querySelectorAll('button')].some((b) => b.textContent === 'Turn off on this phone')).toBe(false);
    expect(text()).toContain('Push is off on this phone.');
    expect(text()).not.toContain('Safari on iPhone');
  });

  it('explains how to turn push on when the browser permission is denied', async () => {
    vi.stubGlobal('Notification', { permission: 'denied' });
    subs = [];
    await mount();
    expect(text()).toContain('Notifications are blocked for this site');
    expect(text()).toContain('Allow notifications for this site in your browser or phone settings, then reload this page.');
    expect([...container.querySelectorAll('button')].some((b) => b.textContent === 'Notify me')).toBe(false);
  });

  const button = (label: string) => [...container.querySelectorAll('button')].find((b) => b.textContent === label)!;

  it('Notify me calls enablePush, stays disabled while in flight, then refetches the list', async () => {
    subs = [];
    let finish: (r: 'subscribed') => void = () => {};
    vi.mocked(enablePush).mockReturnValue(new Promise((r) => (finish = r)));
    await mount();
    await act(async () => button('Notify me').click());
    expect(enablePush).toHaveBeenCalledTimes(1);
    expect(button('Notify me').disabled).toBe(true);
    subs = [phone];
    await act(async () => finish('subscribed'));
    await settle();
    expect(text()).toContain('Safari on iPhone');
    expect(button('Turn off on this phone')).toBeTruthy();
  });

  it.each([
    ['denied', 'Notifications are blocked for this site'],
    ['unsupported', 'This browser cannot receive push notifications.'],
    ['failed', 'Could not save. Please try again.'],
  ] as const)('shows the %s copy', async (result, copy) => {
    subs = [];
    vi.mocked(enablePush).mockResolvedValue(result);
    await mount();
    await act(async () => button('Notify me').click());
    await settle();
    expect(text()).toContain(copy);
    if (result === 'failed') expect(button('Notify me').disabled).toBe(false);
  });

  it('turning off the last row also drops this browser subscription', async () => {
    vi.mocked(unsubscribeThisBrowser).mockClear();
    await mount();
    await act(async () => button('Turn off on this phone').click());
    await settle();
    expect(unsubscribeThisBrowser).toHaveBeenCalledTimes(1);
  });

  it('turning off one of several rows leaves the browser subscription alone', async () => {
    vi.mocked(unsubscribeThisBrowser).mockClear();
    subs = [phone, { ...phone, id: 's2', device_label: 'Chrome on Mac' }];
    await mount();
    await act(async () => container.querySelector<HTMLButtonElement>('button[aria-label$="Chrome on Mac"]')!.click());
    await settle();
    expect(calls.some((c) => c.method === 'DELETE' && c.url === '/v1/push/subscriptions/s2')).toBe(true);
    expect(unsubscribeThisBrowser).not.toHaveBeenCalled();
  });

  describe('this browser row', () => {
    beforeEach(() => localStorage.clear());
    const chrome = { ...phone, id: 's2', device_label: 'Chrome on Mac' };
    const tag = () => [...container.querySelectorAll('span')].filter((e) => e.textContent === 'This browser');

    it('tags only the row the stored id points at, as text', async () => {
      vi.mocked(thisBrowserRowId).mockResolvedValueOnce('s2');
      subs = [phone, chrome];
      await mount();
      expect(tag()).toHaveLength(1);
      expect(tag()[0]!.nextElementSibling?.getAttribute('aria-label')).toBe('Turn off on this phone: Chrome on Mac (this browser)');
    });

    it('tags nothing when the id is unknown', async () => {
      subs = [phone, chrome];
      await mount();
      expect(tag()).toHaveLength(0);
    });

    it('turning off this browser row unsubscribes the browser while other rows remain', async () => {
      vi.mocked(unsubscribeThisBrowser).mockClear();
      vi.mocked(thisBrowserRowId).mockResolvedValue('s2');
      subs = [phone, chrome];
      await mount();
      await act(async () => container.querySelector<HTMLButtonElement>('button[aria-label$="(this browser)"]')!.click());
      await settle();
      expect(calls.some((c) => c.method === 'DELETE' && c.url === '/v1/push/subscriptions/s2')).toBe(true);
      expect(unsubscribeThisBrowser).toHaveBeenCalledTimes(1);
      vi.mocked(thisBrowserRowId).mockResolvedValue(null);
    });

    it('turning off another row leaves the browser subscription alone', async () => {
      vi.mocked(unsubscribeThisBrowser).mockClear();
      vi.mocked(thisBrowserRowId).mockResolvedValue('s2');
      subs = [phone, chrome];
      await mount();
      await act(async () => container.querySelector<HTMLButtonElement>('button[aria-label$="Safari on iPhone"]')!.click());
      await settle();
      expect(calls.some((c) => c.method === 'DELETE' && c.url === '/v1/push/subscriptions/s1')).toBe(true);
      expect(unsubscribeThisBrowser).not.toHaveBeenCalled();
      vi.mocked(thisBrowserRowId).mockResolvedValue(null);
    });

    it('a stored id the list does not hold is unknown: untagged, last-row rule, storage kept', async () => {
      vi.mocked(unsubscribeThisBrowser).mockClear();
      localStorage.setItem('dojo.push.this-browser', JSON.stringify({ id: 'gone', endpoint: 'e' }));
      vi.mocked(thisBrowserRowId).mockResolvedValue('gone');
      await mount();
      expect(tag()).toHaveLength(0);
      await act(async () => button('Turn off on this phone').click());
      await settle();
      expect(unsubscribeThisBrowser).toHaveBeenCalledTimes(1);
      expect(localStorage.getItem('dojo.push.this-browser')).not.toBeNull();
      vi.mocked(thisBrowserRowId).mockResolvedValue(null);
    });

    it('a 404 on this browser row clears its stored id', async () => {
      localStorage.setItem('dojo.push.this-browser', JSON.stringify({ id: 's2', endpoint: 'E' }));
      vi.mocked(thisBrowserRowId).mockResolvedValue('s2');
      gone.add('s2');
      subs = [phone, chrome];
      await mount();
      await act(async () => container.querySelector<HTMLButtonElement>('button[aria-label$="(this browser)"]')!.click());
      await settle();
      expect(localStorage.getItem('dojo.push.this-browser')).toBeNull();
      vi.mocked(thisBrowserRowId).mockResolvedValue(null);
    });

    it('a 404 on another row keeps this browser stored id', async () => {
      localStorage.setItem('dojo.push.this-browser', JSON.stringify({ id: 's2', endpoint: 'E' }));
      vi.mocked(thisBrowserRowId).mockResolvedValue('s2');
      gone.add('s1');
      subs = [phone, chrome];
      await mount();
      await act(async () => container.querySelector<HTMLButtonElement>('button[aria-label$="Safari on iPhone"]')!.click());
      await settle();
      expect(localStorage.getItem('dojo.push.this-browser')).not.toBeNull();
      vi.mocked(thisBrowserRowId).mockResolvedValue(null);
    });

    it('asks again at click time: a subscription that rotated since render decides', async () => {
      vi.mocked(unsubscribeThisBrowser).mockClear();
      let now: string | null = 's1';
      vi.mocked(thisBrowserRowId).mockImplementation(async () => now);
      subs = [phone, chrome];
      await mount();
      expect(tag()).toHaveLength(1);
      now = 's2';
      await act(async () => container.querySelector<HTMLButtonElement>('button[aria-label$="(this browser)"]')!.click());
      await settle();
      expect(calls.some((c) => c.method === 'DELETE' && c.url === '/v1/push/subscriptions/s1')).toBe(true);
      expect(unsubscribeThisBrowser).not.toHaveBeenCalled();
      vi.mocked(thisBrowserRowId).mockResolvedValue(null);
    });

    it('keeps the stored id when a cached list lacks it, then tags the row once the refetch lists it (real lookup)', async () => {
      const real = (await vi.importActual<typeof import('../lib/push')>('../lib/push')).thisBrowserRowId;
      vi.mocked(thisBrowserRowId).mockImplementation(real);
      vi.stubGlobal('PushManager', class {});
      Object.defineProperty(navigator, 'serviceWorker', {
        value: { ready: Promise.resolve({ pushManager: { getSubscription: async () => ({ endpoint: 'E2' }) } }) },
        configurable: true,
      });
      localStorage.setItem('dojo.push.this-browser', JSON.stringify({ id: 's2', endpoint: 'E2' }));
      const client = new QueryClient();
      client.setQueryData(SUBSCRIPTIONS_KEY, [phone]);
      subs = [phone, chrome];
      await mount(client);
      expect(JSON.parse(localStorage.getItem('dojo.push.this-browser')!)).toEqual({ id: 's2', endpoint: 'E2' });
      expect(tag()).toHaveLength(1);
      expect(tag()[0]!.nextElementSibling?.getAttribute('aria-label')).toContain('Chrome on Mac');
      Reflect.deleteProperty(navigator, 'serviceWorker');
      vi.mocked(thisBrowserRowId).mockResolvedValue(null);
    });
  });

  it('says so when the browser has no notifications at all', async () => {
    vi.stubGlobal('Notification', undefined);
    subs = [];
    await mount();
    expect(text()).toContain('This browser cannot receive push notifications.');
  });
});
