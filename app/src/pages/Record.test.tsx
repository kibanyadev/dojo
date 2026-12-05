// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { routes } from '../routes';
import { resetReadBlock } from '../lib/read';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const me = { id: '1', username: 'irene', github_login: 'irene-gh', email: null, language: 'en', usage_stats: true, analytics_consent: null };
const entries = [
  { kind: 'role', ref: 'support-l1', title: 'Support L1', passed_at: '2026-11-14T10:00:00Z', label: 'verified' },
  { kind: 'role', ref: 'foundations', title: 'Foundations', passed_at: '2026-10-30T10:00:00Z', label: 'practice' },
  { kind: 'item', ref: 'support-l1/disk-01', title: 'Disk full', passed_at: '2026-11-01T10:00:00Z', label: 'practice', shown: false },
];

type Call = { url: string; method: string; body: unknown };
let calls: Call[];
let record: { shared: boolean; name: string | null; entries: object[] };
let put: (url: string, body: Record<string, unknown>) => Response;
let container: HTMLDivElement;
let root: Root;

async function settle() {
  for (let i = 0; i < 4; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
}

async function mount() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init: RequestInit = {}) => {
      const method = (init.method ?? 'GET').toUpperCase();
      calls.push({ url, method, body: init.body ? JSON.parse(init.body as string) : undefined });
      if (method === 'GET') return url === '/v1/me' ? Response.json(me) : url === '/v1/record' ? Response.json(record) : new Response(null, { status: 404 });
      return put(url, JSON.parse(init.body as string));
    }),
  );
  const router = createMemoryRouter(routes, { initialEntries: ['/record'] });
  await act(async () => {
    root.render(
      <QueryClientProvider client={new QueryClient()}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
  });
  await settle();
}

const nameInput = () => container.querySelector<HTMLInputElement>('input[name=record_name]')!;
const button = (re: RegExp) => [...container.querySelectorAll('button')].find((b) => re.test(b.textContent ?? ''))!;
const sw = (i: number) => container.querySelectorAll<HTMLInputElement>('input[role=switch]')[i]!;
const click = (el: HTMLElement) => act(async () => el.click());
async function type(value: string) {
  const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!;
  await act(async () => {
    setter.call(nameInput(), value);
    nameInput().dispatchEvent(new Event('input', { bubbles: true }));
  });
}

beforeEach(() => {
  resetReadBlock();
  vi.stubGlobal('EventSource', undefined);
  calls = [];
  record = { shared: false, name: null, entries };
  put = () => Response.json({});
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

describe('R5 track record', () => {
  it('lists entries with their labels, off by default and with an empty name', async () => {
    await mount();
    expect(container.querySelector('h1')?.textContent).toBe('Work an employer can open');
    const cards = [...container.querySelectorAll('ul[aria-label="Your track record"] > li')].map((li) => li.textContent);
    expect(cards[0]).toContain('Verified by Stack Dojo');
    expect(cards[1]).toContain('Foundations');
    expect(cards[1]).toContain('Practice');
    expect(sw(0).checked).toBe(false);
    expect(nameInput().value).toBe('');
    expect(container.textContent).toContain('Shown only on your share link. Leave it empty to stay anonymous.');
  });

  it('shows the empty state before the first pass', async () => {
    record.entries = [];
    await mount();
    expect(container.textContent).toContain('Your record fills in as you pass tickets and roles.');
  });

  it('saves a typed name and sends a blank one to clear it', async () => {
    put = (_u, b) => Response.json({ name: (b.name as string).trim() || null });
    record.name = 'Irene M';
    await mount();
    expect(nameInput().value).toBe('Irene M');
    await type('  Irene Martín ');
    await click(button(/^Save/));
    await settle();
    expect(calls.find((c) => c.method === 'PUT')).toMatchObject({ url: '/v1/record/name', body: { name: '  Irene Martín ' } });
    expect(nameInput().value).toBe('Irene Martín');
    await type('   ');
    await click(button(/^Save/));
    await settle();
    expect(calls.filter((c) => c.url === '/v1/record/name')[1]?.body).toEqual({ name: '   ' });
    expect(nameInput().value).toBe('');
  });

  it('blocks a name that breaks a rule before sending, and words the API rule', async () => {
    put = () => Response.json({ error: 'invalid_name', rule: 'control_character' }, { status: 400 });
    await mount();
    await type('bad‮name');
    expect(button(/^Save/).disabled).toBe(true);
    expect(container.textContent).toContain('Remove hidden or control characters.');
    await type('fine name');
    await click(button(/^Save/));
    await settle();
    expect(container.textContent).toContain('Remove hidden or control characters.');
  });

  it('turns sharing on, shows the link once, and turns it off', async () => {
    put = (_u, b) => (b.shared === false ? Response.json({ shared: false }) : Response.json({ shared: true, url: 'https://dojo.test/r/tok' }));
    await mount();
    await click(sw(0));
    await settle();
    expect(calls.find((c) => c.method === 'PUT')).toMatchObject({ url: '/v1/record/share', body: { shared: true } });
    expect(container.querySelector<HTMLInputElement>('input[aria-label="Your share link"]')?.value).toBe('https://dojo.test/r/tok');
    expect(button(/Copy link/)).toBeTruthy();
    expect(button(/Regenerate/)).toBeTruthy();
    await click(sw(0));
    await settle();
    expect(container.querySelector('input[aria-label="Your share link"]')).toBeNull();
    expect(sw(0).checked).toBe(false);
  });

  it('regenerates the link', async () => {
    record.shared = true;
    put = () => Response.json({ shared: true, url: 'https://dojo.test/r/new' });
    await mount();
    expect(container.querySelector('input[aria-label="Your share link"]')).toBeNull();
    await click(button(/Regenerate/));
    await settle();
    expect(calls.find((c) => c.method === 'PUT')?.body).toEqual({ regenerate: true });
    expect(container.querySelector<HTMLInputElement>('input[aria-label="Your share link"]')?.value).toBe('https://dojo.test/r/new');
  });

  it('shows and hides a practice item', async () => {
    put = (_u, b) => Response.json({ ref: 'support-l1/disk-01', shown: b.shown });
    await mount();
    expect(sw(1).checked).toBe(false);
    await click(sw(1));
    await settle();
    expect(calls.find((c) => c.method === 'PUT')).toMatchObject({ url: '/v1/record/items/support-l1/disk-01', body: { shown: true } });
    expect(sw(1).checked).toBe(true);
  });

  it('says so when sharing could not change', async () => {
    put = () => new Response(null, { status: 500 });
    await mount();
    await click(sw(0));
    await settle();
    expect(container.textContent).toContain('Could not change sharing.');
    expect(sw(0).checked).toBe(false);
  });
});
