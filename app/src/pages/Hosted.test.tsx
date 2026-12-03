// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { routes } from '../routes';
import { setOffline } from '../lib/offline';
import type { HostedLab } from '../lib/lab';
import type { Onboarding } from '../lib/onboarding';
import { resetReadBlock, type Ticket } from '../lib/read';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

class FakeES {
  readyState = 1;
  onerror: (() => void) | null = null;
  addEventListener() {}
  close() {
    this.readyState = 2;
  }
}

const ID = 'support-l1/perms-03';
const learner = { id: '1', username: 'irene', github_login: 'irene', email: null, language: 'en', usage_stats: true, analytics_consent: null };
const ticket = (progress: Ticket['progress'] = null): Ticket => ({ id: ID, title: 'The shared folder stopped accepting uploads', role: 'support-l1', est_minutes: 40, tags: [], brief: 'Brief.', hint_count: 0, hints: [], progress });
const lab = (state: HostedLab['state']): HostedLab => ({
  id: 'l1',
  item_id: 'support-l1/other-01',
  item_title: 'Other',
  state,
  queue_position: null,
  from_pool: true,
  steps: [],
  created_at: '2026-12-01T10:00:00Z',
  ready_at: null,
  expires_at: null,
  ended_at: null,
  end_reason: null,
});

type Call = { url: string; method: string; body: string | null };
let container: HTMLDivElement;
let root: Root;
let router: ReturnType<typeof createMemoryRouter>;
let calls: Call[];
let hostedOpen: boolean;
let hostedDefault: boolean;
let current: HostedLab | null;
let startAnswer: { status: number; body?: unknown };
let startDelayMs = 0;
let onboarding: Onboarding;
let ticketBody: Ticket;

function stubApi() {
  calls = [];
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init: RequestInit = {}) => {
      const method = (init.method ?? 'GET').toUpperCase();
      calls.push({ url, method, body: typeof init.body === 'string' ? init.body : null });
      if (url === '/v1/me') return Response.json({ ...learner, hosted_open: hostedOpen, hosted_default: hostedDefault });
      if (url === '/v1/labs/current') return Response.json({ lab: current });
      if (url === '/v1/labs' && method === 'POST') await new Promise((r) => setTimeout(r, startDelayMs));
      if (url === '/v1/labs' && method === 'POST') return startAnswer.body === undefined ? new Response(null, { status: startAnswer.status }) : Response.json(startAnswer.body, { status: startAnswer.status });
      if (url === `/v1/tickets/${ID}`) return Response.json(ticketBody);
      if (url === '/v1/onboarding') return Response.json(onboarding);
      if (url === '/v1/today') return Response.json({ current: null, next: null, role: null, all_passed: false });
      return new Response(null, { status: 404 });
    }),
  );
}

async function until(check: () => boolean, tries = 300) {
  for (let i = 0; i < tries && !check(); i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
  expect(check()).toBe(true);
}

async function mount(path: string) {
  router = createMemoryRouter(routes, { initialEntries: [path] });
  await act(async () => {
    root.render(
      <QueryClientProvider client={new QueryClient()}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
  });
}

const text = () => container.textContent ?? '';
const button = (name: string) => [...container.querySelectorAll('button')].find((b) => b.textContent?.startsWith(name));
const link = (name: string) => [...container.querySelectorAll('a')].find((a) => a.textContent === name);
const click = (el: Element | undefined) => act(async () => (el as HTMLElement).click());
const reads = () => calls.filter((c) => c.url === '/v1/labs/current' && c.method === 'GET').length;
const posts = () => calls.filter((c) => c.url === '/v1/labs' && c.method === 'POST');
const START = 'Start on a hosted machine';

beforeEach(() => {
  resetReadBlock();
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
  vi.stubGlobal('EventSource', FakeES);
  hostedOpen = true;
  hostedDefault = true;
  startDelayMs = 0;
  current = null;
  startAnswer = { status: 202, body: { lab: lab('queued') } };
  ticketBody = ticket();
  onboarding = { next_step: 'o3', path: { slug: 'systems-devops', chosen: true }, cli_connected: true, first_ticket: null, checks: [] };
  stubApi();
});
afterEach(() => {
  setOffline(false);
  act(() => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

describe('L3 Start on a hosted machine', () => {
  it('shows the button next to the copy box while hosted_open is true', async () => {
    await mount(`/t/${ID}`);
    await until(() => button(START) !== undefined);
    expect(container.querySelector(`button[aria-label="Copy command: dojo start ${ID}"]`)).not.toBeNull();
    expect(link('Your hosted lab')).toBeUndefined();
  });

  it('hides it on a ticket that is not failed when hosted_default is false', async () => {
    hostedDefault = false;
    await mount(`/t/${ID}`);
    await until(() => text().includes('Start this ticket'));
    await act(async () => new Promise((r) => setTimeout(r, 30)));
    expect(button(START)).toBeUndefined();
  });

  it('offers it on the failed view with hosted_open alone', async () => {
    hostedDefault = false;
    ticketBody = ticket({ state: 'started', lab: 'local', lab_state: 'failed', check_count: 0, last_check_ok: null, last_check_at: null, last_check_passed: null, last_check_total: null, last_check_output: null, first_passed_at: null, passed_seconds: null, passed_commit: null });
    await mount(`/t/${ID}`);
    await until(() => button(START) !== undefined);
  });

  it('hides it and keeps the page as it was while hosted_open is false', async () => {
    hostedOpen = false;
    await mount(`/t/${ID}`);
    await until(() => text().includes('Start this ticket'));
    await act(async () => new Promise((r) => setTimeout(r, 30)));
    expect(button(START)).toBeUndefined();
    expect(calls.some((c) => c.url === '/v1/labs/current')).toBe(false);
  });

  it('keeps today’s "online lab is not available yet" line only while hosted_open is false', async () => {
    ticketBody = ticket({ state: 'started', lab: 'local', lab_state: 'failed', check_count: 0, last_check_ok: null, last_check_at: null, last_check_passed: null, last_check_total: null, last_check_output: null, first_passed_at: null, passed_seconds: null, passed_commit: null });
    hostedOpen = false;
    await mount(`/t/${ID}`);
    await until(() => text().includes('The lab didn'));
    expect(text()).toContain('An online lab is not available yet.');
    act(() => root.unmount());
    root = createRoot(container);
    hostedOpen = true;
    stubApi();
    await mount(`/t/${ID}`);
    await until(() => button(START) !== undefined);
    expect(text()).not.toContain('An online lab is not available yet.');
  });

  it('posts the ticket id and opens H1 on success', async () => {
    await mount(`/t/${ID}`);
    await until(() => button(START) !== undefined);
    await click(button(START));
    await until(() => router.state.location.pathname === '/lab');
    expect(posts()).toHaveLength(1);
    expect(JSON.parse(posts()[0]!.body ?? '{}')).toEqual({ item_id: ID });
  });

  it('opens H1 on a 409 lab_open', async () => {
    startAnswer = { status: 409, body: { error: 'lab_open', item_id: 'support-l1/other-01' } };
    await mount(`/t/${ID}`);
    await until(() => button(START) !== undefined);
    await click(button(START));
    await until(() => router.state.location.pathname === '/lab');
  });

  it('says hosted labs are closed on a 403 hosted_closed and stays on the ticket', async () => {
    startAnswer = { status: 403, body: { error: 'hosted_closed' } };
    await mount(`/t/${ID}`);
    await until(() => button(START) !== undefined);
    await click(button(START));
    await until(() => container.querySelector('[role="alert"]')?.textContent === 'Hosted labs are coming soon.');
    expect(router.state.location.pathname).toBe(`/t/${ID}`);
    expect(button(START)?.disabled).toBe(false);
  });

  it('says to wait on a 429 and stays on the ticket', async () => {
    startAnswer = { status: 429 };
    await mount(`/t/${ID}`);
    await until(() => button(START) !== undefined);
    await click(button(START));
    await until(() => text().includes('You started several machines in a row.'));
    expect(router.state.location.pathname).toBe(`/t/${ID}`);
  });

  it('sends exactly one POST however many times it is clicked while the start is slow', async () => {
    startDelayMs = 80;
    await mount(`/t/${ID}`);
    await until(() => button(START) !== undefined);
    const btn = button(START);
    await click(btn);
    await click(btn);
    await click(btn);
    expect(button('Starting')?.disabled).toBe(true);
    await until(() => router.state.location.pathname === '/lab');
    expect(posts()).toHaveLength(1);
  });

  it('signs the learner out on a 401 without a message or a navigation', async () => {
    startAnswer = { status: 401 };
    await mount(`/t/${ID}`);
    await until(() => button(START) !== undefined);
    await click(button(START));
    await until(() => button(START) === undefined);
    expect(text()).not.toContain('Something went wrong');
    expect(container.querySelector('[role="alert"]')?.textContent ?? '').toBe('');
    expect(router.state.location.pathname).not.toBe('/lab');
  });

  it('disables the button while offline and sends nothing', async () => {
    await mount(`/t/${ID}`);
    await until(() => button(START) !== undefined);
    await act(async () => setOffline(true));
    expect(button(START)?.disabled).toBe(true);
    await click(button(START));
    expect(posts()).toHaveLength(0);
  });

  it.each(['queued', 'preparing', 'stopping'] as const)('links to the hosted lab instead of the button while one is %s', async (state) => {
    current = lab(state);
    await mount(`/t/${ID}`);
    await until(() => link('Your hosted lab') !== undefined);
    expect(link('Your hosted lab')?.getAttribute('href')).toBe('/lab');
    expect(button(START)).toBeUndefined();
  });

  it.each(['ready', 'running'] as const)('says Open the terminal while the lab for this ticket is %s, whatever hosted_default is', async (state) => {
    current = { ...lab(state), item_id: ID };
    hostedDefault = false;
    await mount(`/t/${ID}`);
    await until(() => link('Open the terminal') !== undefined);
    expect(container.querySelectorAll('a[href="/lab"]')).toHaveLength(1);
    expect(link('Open the terminal')?.getAttribute('href')).toBe('/lab');
    expect(button(START)).toBeUndefined();
  });

  it('draws exactly one terminal link when hosted_default is true too', async () => {
    current = { ...lab('running'), item_id: ID };
    await mount(`/t/${ID}`);
    await until(() => link('Open the terminal') !== undefined);
    await act(async () => new Promise((r) => setTimeout(r, 0)));
    expect(container.querySelectorAll('a[href="/lab"]')).toHaveLength(1);
  });

  it('also says Open the terminal on another ticket while a lab is ready', async () => {
    current = lab('ready');
    await mount(`/t/${ID}`);
    await until(() => link('Open the terminal') !== undefined);
    expect(link('Open the terminal')?.getAttribute('href')).toBe('/lab');
  });

  it('shows no terminal link while the lab is not ready or running', async () => {
    current = lab('preparing');
    await mount(`/t/${ID}`);
    await until(() => reads() > 0);
    await until(() => link('Your hosted lab') !== undefined);
    expect(link('Open the terminal')).toBeUndefined();
  });

  it('shows no terminal link and reads no lab while hosted_open is false', async () => {
    current = { ...lab('ready'), item_id: ID };
    hostedOpen = false;
    await mount(`/t/${ID}`);
    await until(() => container.textContent?.includes('dojo start') === true);
    expect(link('Open the terminal')).toBeUndefined();
    expect(reads()).toBe(0);
  });

  it('offers the button again when the current lab has ended', async () => {
    current = lab('ended');
    await mount(`/t/${ID}`);
    await until(() => button(START) !== undefined);
    expect(link('Your hosted lab')).toBeUndefined();
  });
});

const MACHINE = ['memory', 'disk', 'cpu', 'virtualization', 'vm_manager', 'git'];
const failing = () => MACHINE.map((id) => ({ id, status: id === 'vm_manager' ? ('fail' as const) : ('ok' as const), text: `${id} text`, fix: '' }));
const BLOCKED_CLOSED = 'Hosted labs arrive later. Choose this to go on with your SSH key and practice repo now. You can start labs once hosted ones open, or fix the lines above and run dojo doctor again. Turn it off in Settings any time.';
const BLOCKED_CLOSED_DEFAULT = 'You already chose a hosted lab. Hosted labs arrive later: go on with your SSH key and practice repo, and start labs once hosted ones open. Turn it off in Settings any time.';
const BLOCKED_OPEN = 'Hosted labs run on our machines, so your computer does not need to pass these lines. Choose this to go on with your SSH key and practice repo, then start your tickets on a hosted machine. You can also fix the lines above and run dojo doctor again. Turn it off in Settings any time.';
const BLOCKED_OPEN_DEFAULT = 'You already chose a hosted lab. Go on with your SSH key and practice repo, then start your tickets on a hosted machine. Turn it off in Settings any time.';
const blockedCopy = () => container.querySelector('[aria-label="Hosted lab"] p')?.textContent;

describe('O3 hosted copy keyed on hosted_open', () => {
  it.each([
    [false, false, BLOCKED_CLOSED],
    [false, true, BLOCKED_CLOSED_DEFAULT],
    [true, false, BLOCKED_OPEN],
    [true, true, BLOCKED_OPEN_DEFAULT],
  ])('hosted_open %s, hosted_default %s', async (open, hostedDefault, expected) => {
    hostedOpen = open;
    onboarding = { ...onboarding, hosted_default: hostedDefault, checks: failing() };
    await mount('/start/doctor');
    if (!hostedDefault) {
      await until(() => button("I can't fix this") !== undefined);
      await click(button("I can't fix this"));
    }
    await until(() => text().includes('Use a hosted lab instead'));
    // /v1/me may answer after the onboarding read; wait for the copy that matches the flag.
    await until(() => blockedCopy() === expected);
  });
});

const FIRST = { id: 'foundations/terminal-01', title: 'Who is filling the disk?', state: null, commit_state: null };
const CLOSED_SECTION = 'You chose a hosted lab, and dojo start will say the same. Turn the hosted default off in Settings to start a local lab.';

describe('O5 hosted copy keyed on hosted_open', () => {
  beforeEach(() => {
    onboarding = { next_step: 'o5', path: { slug: 'systems-devops', chosen: true }, cli_connected: true, hosted_default: true, first_ticket: FIRST };
    stubApi();
  });
  const first = (over: Partial<Ticket> = {}) => {
    ticketBody = { ...ticket(), id: FIRST.id, ...over };
  };

  it('keeps today’s copy and offers no start while hosted_open is false', async () => {
    hostedOpen = false;
    first();
    stubApi();
    await mount('/start/first');
    await until(() => text().includes('Hosted labs are coming soon'));
    await act(async () => new Promise((r) => setTimeout(r, 30)));
    expect(container.querySelector('h2[class*="17px"]')).not.toBeNull();
    expect(container.querySelector('[aria-label="Hosted lab"] p')?.textContent).toBe(CLOSED_SECTION);
    expect(text()).toContain('Hosted labs are not open yet. Your key and repo are ready, so you are not behind.');
    expect(text()).toContain('Hosted labs are coming soon.');
    expect(button(START)).toBeUndefined();
    expect(calls.some((c) => c.url === '/v1/labs/current')).toBe(false);
  });

  it('offers the hosted start for the first ticket while hosted_open is true', async () => {
    first();
    stubApi();
    await mount('/start/first');
    await until(() => button(START) !== undefined);
    expect(text()).not.toContain('Hosted labs are coming soon');
    expect(text()).toContain('Start on a hosted machine');
    await click(button(START));
    await until(() => router.state.location.pathname === '/lab');
    expect(JSON.parse(posts()[0]!.body ?? '{}')).toEqual({ item_id: FIRST.id });
  });

  it('links to a running hosted lab instead', async () => {
    first();
    current = lab('preparing');
    stubApi();
    await mount('/start/first');
    await until(() => link('Your hosted lab') !== undefined);
    expect(button(START)).toBeUndefined();
    expect(text()).not.toContain('not started yet');
    expect(container.querySelector('[role="status"]')?.textContent).toContain('Your hosted lab is getting ready.');
  });

  it('says the machine is ready when it is', async () => {
    first();
    current = lab('ready');
    stubApi();
    await mount('/start/first');
    await until(() => text().includes('Your hosted machine is ready.'));
    expect(text()).not.toContain('not started yet');
  });

  it('says the lab is not started only when there is none', async () => {
    first();
    stubApi();
    await mount('/start/first');
    await until(() => text().includes('Your hosted lab is not started yet.'));
  });
});
