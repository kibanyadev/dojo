// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { routes } from '../routes';
import { resetReadBlock } from '../lib/read';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const base = { id: '1', username: 'irene', github_login: 'irene-gh', email: null, language: 'en', usage_stats: true, analytics_consent: null };
const role = (slug: string, title: string, o: object = {}) => ({ slug, title, summary: '', locked: false, passed: false, tickets_passed: 0, tickets_total: 2, items: [], ...o });
const path = { path: 'systems-devops', chosen: false, roles: [role('foundations', 'Foundations', { passed: true }), role('support-l1', 'Support L1'), role('systems-l2', 'Systems L2')] };
const catalog = {
  catalog_version: 'v1',
  paths: [{ slug: 'systems-devops', title: 'Systems and DevOps', status: 'available', position: 1 }],
  roles: [
    { slug: 'foundations', title: 'Foundations', summary: '', kind: 'foundations', has_exam: false, advanced: false },
    { slug: 'support-l1', title: 'Support L1', summary: '', kind: 'role', has_exam: true, advanced: false },
    { slug: 'systems-l2', title: 'Systems L2', summary: '', kind: 'role', has_exam: true, advanced: false },
  ],
  path_roles: [],
  items: [],
};

let calls: { url: string; method: string; body?: unknown }[];
let meBody: object;
let rules: object | number;
let container: HTMLDivElement;
let root: Root;

async function mount(at: string) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init: RequestInit = {}) => {
      const method = (init.method ?? 'GET').toUpperCase();
      calls.push({ url, method, body: init.body ? JSON.parse(init.body as string) : undefined });
      if (method === 'PATCH') return Response.json({ ...meBody, ...JSON.parse(init.body as string) });
      if (url === '/v1/me') return Response.json(meBody);
      if (url === '/v1/path') return Response.json(path);
      if (url === '/v1/catalog') return Response.json(catalog);
      if (url === '/v1/exams/support-l1') return typeof rules === 'number' ? new Response(null, { status: rules }) : Response.json(rules);
      return new Response(null, { status: 404 });
    }),
  );
  const router = createMemoryRouter(routes, { initialEntries: [at] });
  await act(async () => {
    root.render(
      <QueryClientProvider client={new QueryClient()}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
  });
  for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
}

const testOutLinks = () => [...container.querySelectorAll('a')].filter((a) => /Test out|Support L1 exam/.test(a.textContent ?? ''));

beforeEach(() => {
  resetReadBlock();
  vi.stubGlobal('EventSource', undefined);
  calls = [];
  meBody = base;
  rules = { role: 'support-l1', test_out_allowed: true, passed: false };
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

describe('S1 extra time', () => {
  const sw = () => [...container.querySelectorAll<HTMLInputElement>('input[role=switch]')].find((i) => i.closest('label')?.textContent?.includes('Extra time'))!;

  it('reads the setting from /v1/me and saves a change', async () => {
    meBody = { ...base, extra_time: false };
    await mount('/settings');
    expect(sw().checked).toBe(false);
    expect(container.textContent).toContain('No proof asked. Applies to the next exam you start.');
    await act(async () => sw().click());
    await act(async () => new Promise((r) => setTimeout(r, 5)));
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({ extra_time: true });
    expect(sw().checked).toBe(true);
  });

  it('puts the old value back when the save fails', async () => {
    meBody = { ...base, extra_time: true };
    await mount('/settings');
    vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 500 })));
    await act(async () => sw().click());
    await act(async () => new Promise((r) => setTimeout(r, 5)));
    expect(sw().checked).toBe(true);
    expect(container.textContent).toContain('Could not save.');
  });
});

describe('Test out', () => {
  it('is offered on S1 and on R1 for the role the learner is on, where the exam allows it', async () => {
    await mount('/settings');
    expect(testOutLinks().map((a) => a.getAttribute('href'))).toEqual(['/exam/support-l1']);
    act(() => root.unmount());
    root = createRoot(container);
    await mount('/path');
    const links = testOutLinks();
    expect(links).toHaveLength(1);
    expect(links[0]?.textContent).toContain('Test out of Support L1');
    expect(links[0]?.getAttribute('href')).toBe('/exam/support-l1');
    expect(calls.some((c) => c.url === '/v1/exams/systems-l2')).toBe(false);
  });

  it.each([
    ['the exam does not allow it', { role: 'support-l1', test_out_allowed: false, passed: false }],
    ['the role is passed', { role: 'support-l1', test_out_allowed: true, passed: true }],
    ['the rules are missing', 404],
  ])('is not offered when %s', async (_n, r) => {
    rules = r;
    await mount('/settings');
    expect(testOutLinks()).toHaveLength(0);
    act(() => root.unmount());
    root = createRoot(container);
    await mount('/path');
    expect(testOutLinks()).toHaveLength(0);
  });
});
