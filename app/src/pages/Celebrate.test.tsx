// @vitest-environment jsdom
import { readFileSync } from 'node:fs';
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { routes } from '../routes';
import { resetReadBlock, type Belt } from '../lib/read';
import { celebrateTarget } from '../components/ReplyEditor';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const me = { id: '1', username: 'irene', github_login: 'irene-gh', email: null, language: 'en', usage_stats: true, analytics_consent: null };

const markItem = (over: Record<string, unknown> = {}) => ({
  id: 'm1',
  kind: 'mark',
  ref: 'clear-handoff',
  title: 'Belt mark: A clear handoff',
  body: 'x',
  url: '/celebrate/m1',
  read: false,
  at: new Date().toISOString(),
  detail: { slug: 'clear-handoff', title: 'A clear handoff', summary: 'Hand over a shift so the next person can carry on', belt: 'white', held: true, total: 4 },
  ...over,
});

const beltItem = (over: Record<string, unknown> = {}) => ({
  id: 'b1',
  kind: 'belt',
  ref: 'white',
  title: 'White belt',
  body: 'x',
  url: '/celebrate/b1',
  read: false,
  at: new Date().toISOString(),
  detail: { belt: 'white', title: 'White belt', next_belt: 'yellow' },
  ...over,
});

const marks = (heldCount: number) =>
  ['written-english', 'clear-handoff', 'standup-update', 'feedback-round'].map((slug, i) => ({
    slug,
    title: `Title ${slug}`,
    summary: `Summary ${slug}`,
    held: i < heldCount,
    awarded_at: i < heldCount ? '2026-12-02T18:10:00Z' : null,
  }));

const belt = (heldCount: number, over: Partial<Belt> = {}): Belt => ({
  belt: 'white',
  title: 'White belt',
  complete: heldCount === 4,
  held: heldCount,
  total: 4,
  next_belt: 'yellow',
  marks: marks(heldCount),
  ...over,
});

let served: Record<string, unknown>;
let beltBody: Belt;
let beltStatus = 200;
let calls: { url: string; method: string }[];
let container: HTMLDivElement;
let root: Root;
let router: ReturnType<typeof createMemoryRouter>;

function stub() {
  calls = [];
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init: RequestInit = {}) => {
      const method = (init.method ?? 'GET').toUpperCase();
      calls.push({ url, method });
      if (url === '/v1/me') return Response.json(me);
      if (url === '/v1/belt') return beltStatus === 200 ? Response.json(beltBody) : new Response(null, { status: beltStatus });
      if (url === '/v1/today') return Response.json({ current: null, next: { id: 'support-l1/ssh-01', title: 'ssh', state: null, lab_state: null }, role: null, all_passed: false });
      if (url.startsWith('/v1/inbox?')) return Response.json({ unread: 0, next: null, items: [] });
      const read = /^\/v1\/inbox\/([^/]+)\/read$/.exec(url);
      if (method === 'POST' && read) {
        const item = served[decodeURIComponent(read[1] ?? '')] as { read: boolean } | undefined;
        if (item) item.read = true;
        return new Response(null, { status: 204 });
      }
      const one = /^\/v1\/inbox\/([^/]+)$/.exec(url);
      if (one) {
        const item = served[decodeURIComponent(one[1] ?? '')];
        return item ? Response.json(item) : Response.json({ error: 'not_found' }, { status: 404 });
      }
      return Response.json({ error: 'x' }, { status: 404 });
    }),
  );
}

async function settle() {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
}

async function mount(path: string) {
  stub();
  router = createMemoryRouter(routes, { initialEntries: [path] });
  await act(async () => {
    root.render(
      <QueryClientProvider client={new QueryClient()}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
  });
  await settle();
}

const text = () => container.textContent ?? '';
const readPosts = () => calls.filter((c) => c.method === 'POST' && c.url.endsWith('/read')).map((c) => c.url);

beforeEach(() => {
  resetReadBlock();
  vi.stubGlobal('EventSource', undefined);
  beltBody = belt(2);
  beltStatus = 200;
  served = { m1: markItem(), b1: beltItem() };
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

describe('L7 belt mark', () => {
  it('draws the mark, the belt strip and one way on', async () => {
    await mount('/celebrate/m1');
    const h1 = container.querySelector('h1')!;
    expect(h1.textContent).toBe('Belt mark: A clear handoff earned.');
    expect(text()).toContain('White belt · mark 2 of 4');
    expect(container.querySelector('[role="img"]')?.getAttribute('aria-label')).toBe('white belt, 2 of 4 marks');
    expect(text()).toContain('just earned');
    expect(text()).toContain('What you can do now');
    expect(text()).toContain('Hand over a shift so the next person can carry on');
    const next = [...container.querySelectorAll('a')].find((a) => a.textContent === 'Next ticket')!;
    expect(next.getAttribute('href')).toBe('/t/support-l1/ssh-01');
  });

  it('moves focus to the heading on load', async () => {
    await mount('/celebrate/m1');
    expect(document.activeElement).toBe(container.querySelector('h1'));
  });

  it('marks the item read once on open and keeps the pill for this visit', async () => {
    await mount('/celebrate/m1');
    expect(readPosts()).toEqual(['/v1/inbox/m1/read']);
    expect(text()).toContain('just earned');
  });

  it('does not post a read for an item that is already read, and shows no pill', async () => {
    served = { m1: markItem({ read: true }) };
    await mount('/celebrate/m1');
    expect(readPosts()).toEqual([]);
    expect(text()).not.toContain('just earned');
  });

  it('still shows the mark when the belt read fails', async () => {
    beltStatus = 404;
    await mount('/celebrate/m1');
    expect(container.querySelector('h1')?.textContent).toBe('Belt mark: A clear handoff earned.');
    expect(container.querySelector('[role="img"]')).toBeNull();
  });
});

describe('L8 belt', () => {
  it('reads the count and the next belt', async () => {
    beltBody = belt(4);
    await mount('/celebrate/b1');
    expect(container.querySelector('h1')?.textContent).toBe('Four marks. Yellow belt tied on.');
    expect(text()).toContain('White belt · 4 of 4 marks');
    expect(container.querySelector('[role="img"]')?.getAttribute('aria-label')).toBe('white belt, 4 of 4 marks');
    for (const slug of ['written-english', 'clear-handoff', 'standup-update', 'feedback-round']) expect(text()).toContain(`Summary ${slug}`);
    expect([...container.querySelectorAll('a')].some((a) => a.textContent === 'Back to Today' && a.getAttribute('href') === '/today')).toBe(true);
    expect(readPosts()).toEqual(['/v1/inbox/b1/read']);
  });

  it('closes the last belt without a next one', async () => {
    served = { b1: beltItem({ detail: { belt: 'black', title: 'Black belt', next_belt: null } }) };
    beltBody = belt(4, { belt: 'black', title: 'Black belt', next_belt: null });
    await mount('/celebrate/b1');
    expect(container.querySelector('h1')?.textContent).toBe('Four marks. Black belt complete.');
  });
});

describe('not found', () => {
  it('says so for an unknown or foreign id and posts no read', async () => {
    await mount('/celebrate/nope');
    expect(container.querySelector('[role="alert"]')?.textContent).toContain('We could not find that.');
    expect(readPosts()).toEqual([]);
  });

  it('treats an inbox item of another kind as not found', async () => {
    served = { c1: { id: 'c1', kind: 'check', ref: 'x', title: 't', body: 'b', url: '/t/x', read: false, at: new Date().toISOString() } };
    await mount('/celebrate/c1');
    expect(container.querySelector('[role="alert"]')?.textContent).toContain('We could not find that.');
    expect(readPosts()).toEqual([]);
  });
});

describe('after a submit', () => {
  it('opens the belt before the mark, once', () => {
    expect(
      celebrateTarget([
        { kind: 'mark', inbox_id: 'a b' },
        { kind: 'belt', inbox_id: 'z' },
      ]),
    ).toBe('/celebrate/z');
    expect(celebrateTarget([{ kind: 'mark', inbox_id: 'a b' }])).toBe('/celebrate/a%20b');
    expect(celebrateTarget([])).toBeNull();
  });
});

describe('reduced motion', () => {
  it('declares the entrance animation and the global reduce rule that switches it off', () => {
    expect(readFileSync('src/styles.css', 'utf8')).toMatch(/\.celebrate-in\s*{\s*animation:/);
    expect(readFileSync('../web/src/styles/tokens.css', 'utf8')).toMatch(/prefers-reduced-motion: reduce\)[\s\S]*animation: none !important/);
  });
});
