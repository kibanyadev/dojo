// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { routes } from '../routes';
import type { HostedLab, StepState } from '../lib/lab';
import { resetReadBlock } from '../lib/read';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const term = vi.hoisted(() => ({ mounts: 0, props: null as { label: string; onLeave: () => void; onStatus?: (s: { kind: string; reason?: string }) => void } | null }));
vi.mock('../components/LazyTerminal', () => ({
  LazyTerminal: (p: NonNullable<typeof term.props>) => {
    term.mounts++;
    term.props = p;
    return <div data-testid="terminal">{p.label}</div>;
  },
}));
let phone = false;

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
  close() {
    this.readyState = 2;
  }
  emit(name: string, data = '{}') {
    for (const fn of this.listeners.get(name) ?? []) fn({ data } as MessageEvent<string>);
  }
}

const me = { id: '1', username: 'irene', github_login: 'irene-gh', email: null, language: 'en', usage_stats: true, analytics_consent: null, hosted_open: true };

function lab(over: Partial<HostedLab> = {}, steps: [StepState, StepState, StepState, StepState] = ['done', 'done', 'active', 'waiting']): HostedLab {
  const ids = ['machine', 'boot', 'setup', 'key'] as const;
  return {
    id: 'l1',
    item_id: 'support-l1/perms-03',
    item_title: 'Fix the permissions',
    state: 'preparing',
    queue_position: null,
    from_pool: true,
    steps: ids.map((id, i) => ({ id, state: steps[i]! })),
    created_at: '2026-12-01T10:00:00Z',
    ready_at: null,
    expires_at: null,
    ended_at: null,
    end_reason: null,
    ...over,
  };
}
const ended = (end_reason: string, state: HostedLab['state'] = 'ended') => lab({ state, end_reason, ended_at: '2026-12-01T10:30:00Z' }, ['done', 'done', 'done', 'done']);

type Call = { url: string; method: string; body: string | null };
let container: HTMLDivElement;
let root: Root;
let calls: Call[];
let current: HostedLab | null;
let meBody: object;
let labStatus: number;
let next: { status: number; body?: unknown } | null;
let router: ReturnType<typeof createMemoryRouter>;

const reads = () => calls.filter((c) => c.url === '/v1/labs/current' && c.method === 'GET').length;

function stubApi() {
  calls = [];
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init: RequestInit = {}) => {
      const method = (init.method ?? 'GET').toUpperCase();
      calls.push({ url, method, body: typeof init.body === 'string' ? init.body : null });
      if (url === '/v1/me') return Response.json(meBody);
      if (url === '/v1/labs/current' && method === 'GET') return labStatus === 200 ? Response.json({ lab: current }) : Response.json({ error: 'x' }, { status: labStatus });
      if (next && (url === '/v1/labs' || url === '/v1/labs/current')) {
        const n = next;
        next = null;
        return n.body === undefined ? new Response(null, { status: n.status }) : Response.json(n.body, { status: n.status });
      }
      if (url === '/v1/reports') return Response.json({}, { status: 201 });
      return Response.json({ error: 'x' }, { status: 404 });
    }),
  );
}

async function until(check: () => boolean, tries = 300) {
  for (let i = 0; i < tries && !check(); i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
  expect(check()).toBe(true);
}

async function mount() {
  router = createMemoryRouter(routes, { initialEntries: ['/lab'] });
  await act(async () => {
    root.render(
      <QueryClientProvider client={new QueryClient()}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
  });
  await until(() => container.querySelector('h1') !== null);
}

beforeEach(() => {
  resetReadBlock();
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
  FakeES.all = [];
  term.mounts = 0;
  term.props = null;
  phone = false;
  vi.stubGlobal('matchMedia', (q: string) => ({ matches: phone, media: q, addEventListener: () => {}, removeEventListener: () => {} }));
  vi.stubGlobal('EventSource', FakeES);
  current = null;
  meBody = me;
  labStatus = 200;
  next = null;
  stubApi();
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

const text = () => container.textContent ?? '';
const h1 = () => container.querySelector('h1')!;
const button = (name: string) => [...container.querySelectorAll('button')].find((b) => b.textContent?.startsWith(name));
const click = (el: Element | undefined) => act(async () => (el as HTMLElement).click());
const live = () => container.querySelector('#lab-live')?.textContent ?? '';

describe('H1 with no lab', () => {
  it('says there is no hosted machine and links to Today', async () => {
    await mount();
    expect(h1().textContent).toBe('No hosted machine running.');
    expect([...container.querySelectorAll('a')].find((a) => a.textContent === 'Back to Today')?.getAttribute('href')).toBe('/today');
    expect(button('Start')).toBeUndefined();
  });

  it('shows the coming-soon copy and offers no start while hosted_open is false', async () => {
    meBody = { ...me, hosted_open: false };
    await mount();
    expect(h1().textContent).toBe('Hosted labs are coming soon');
    expect(text()).not.toContain('No hosted machine running.');
    expect(button('Start')).toBeUndefined();
  });

  it('reads a missing runner (404) as no lab, not as an error', async () => {
    labStatus = 404;
    await mount();
    expect(h1().textContent).toBe('No hosted machine running.');
    expect(container.querySelector('[role=alert]')?.textContent ?? '').toBe('');
  });

  it('offers Retry when the read fails', async () => {
    labStatus = 500;
    await mount();
    await until(() => container.querySelector('[role=alert]') !== null);
    expect(text()).toContain('Could not load');
    labStatus = 200;
    current = lab();
    await click(button('Retry'));
    await until(() => h1().textContent === 'Getting your machine ready');
  });
});

describe('H1 queued', () => {
  beforeEach(() => {
    current = lab({ state: 'queued', queue_position: 3 }, ['waiting', 'waiting', 'waiting', 'waiting']);
  });

  it('says the position, announces it and cancels with DELETE', async () => {
    await mount();
    expect(text()).toContain('All hosted machines are busy. You are number 3 in line; we will start yours as soon as one frees up.');
    expect(live()).toBe('All hosted machines are busy. You are number 3 in line.');
    next = { status: 202, body: { lab: ended('canceled', 'ended') } };
    await click(button('Cancel'));
    expect(calls.find((c) => c.method === 'DELETE')?.url).toBe('/v1/labs/current');
    await until(() => text().includes('Your machine has stopped.'));
  });

  it('reads 204 on cancel as nothing active and refetches nothing stale', async () => {
    await mount();
    next = { status: 204 };
    await click(button('Cancel'));
    await until(() => h1().textContent === 'No hosted machine running.');
  });
});

describe('H1 preparing', () => {
  it('draws the four steps with the canvas words, each with a word as well as a color', async () => {
    current = lab();
    await mount();
    expect(h1().textContent).toBe('Getting your machine ready');
    const items = [...container.querySelectorAll('ol li')].map((li) => li.textContent);
    expect(items).toEqual(['✓DoneReserving a machine for you', '✓DoneStarting it', 'In progressBreaking the server (on purpose)', 'WaitingConnecting your terminal']);
    const bar = container.querySelector('[role=progressbar]')!;
    expect(bar.getAttribute('aria-valuenow')).toBe('63');
    expect(bar.getAttribute('aria-valuetext')).toBe('2 of 4 steps done');
    expect(text()).toContain('Started from your terminal? This page and dojo start show the same progress.');
    expect(text()).not.toContain('A new machine takes up to a minute and a half.');
    expect(text()).toContain('Why a hosted machine');
    expect(text()).toContain('Carmen');
  });

  it('mirrors the CLI and says a cold start takes up to a minute and a half', async () => {
    current = lab({ from_pool: false });
    await mount();
    expect(text()).toContain('A new machine takes up to a minute and a half.');
    const cli = container.querySelector('figure')!;
    expect(cli.textContent).toContain('dojo start support-l1/perms-03 --hosted');
    expect(cli.textContent).toContain('✓ Found a machine');
    expect(cli.textContent).toContain('✓ Machine started');
    expect(cli.textContent).toContain('⠋ breaking the server (on purpose) (3/4)');
  });

  it('shows a skipped key step as skipped, never as failed', async () => {
    current = lab({}, ['done', 'done', 'done', 'skipped']);
    await mount();
    expect(container.querySelectorAll('ol li')[3]!.textContent).toContain('Skipped');
    expect(container.querySelectorAll('ol li')[3]!.textContent).toContain('no SSH key on file');
    expect(container.querySelector('[role=progressbar]')!.getAttribute('aria-valuetext')).toBe('3 of 3 steps done');
    expect(container.querySelector('figure')!.textContent).toContain('No SSH key on file, so none was added');
  });
});

describe('H1 ready', () => {
  it('shows the ticket, when it stops and a Stop button', async () => {
    current = lab({ state: 'ready', expires_at: '2026-12-01T14:32:00Z' }, ['done', 'done', 'done', 'done']);
    await mount();
    expect(h1().textContent).toBe('Your machine is ready');
    expect(text()).toContain('Your machine is ready.');
    expect(text()).toContain('Fix the permissions');
    expect(text()).toMatch(/Stops at \d{2}:\d{2}/);
    next = { status: 202, body: { lab: lab({ state: 'stopping' }, ['done', 'done', 'done', 'done']) } };
    await click(button('Stop'));
    expect(calls.some((c) => c.method === 'DELETE' && c.url === '/v1/labs/current')).toBe(true);
    await until(() => text().includes('Stopping your machine.'));
    expect(button('Start again')).toBeUndefined();
  });
});

const up = (over: Partial<HostedLab> = {}) => lab({ state: 'ready', expires_at: '2027-01-20T14:32:00Z', ...over }, ['done', 'done', 'done', 'done']);
const quota = { plan: 'free', month: '2027-01', used_s: 12000, allowance_s: 36000, left_s: 24000, state: 'ok', resets_at: '2027-02-01T00:00:00Z' };
const terminal = () => container.querySelector('[data-testid=terminal]');

describe('H1 ready and running with the terminal', () => {
  it.each(['ready', 'running'] as const)('mounts the labeled terminal next to the ticket while %s, with Stop and the hours line', async (state) => {
    current = up({ state });
    meBody = { ...me, quota };
    await mount();
    expect(terminal()?.textContent).toBe('Hosted machine, no internet');
    expect(text()).toContain('Fix the permissions');
    expect(text()).toMatch(/Stops at \d{2}:\d{2}/);
    expect(button('Stop')).toBeDefined();
    await until(() => text().includes('Hosted hours left this month: 6 h 40 min.'));
  });

  it('shows the low and out hours lines', async () => {
    current = up();
    meBody = { ...me, quota: { ...quota, state: 'low', left_s: 5400 } };
    await mount();
    await until(() => text().includes('Hosted hours left this month: 1 h 30 min. They are running low.'));
  });

  it('opens no terminal under 768 px and says to use a computer', async () => {
    phone = true;
    current = up();
    await mount();
    expect(terminal()).toBeNull();
    expect(term.mounts).toBe(0);
    expect(text()).toContain('Your machine is ready.');
    expect(text()).toContain('The terminal needs a computer: open this page on one.');
    expect(button('Stop')).toBeDefined();
  });

  it('opens no terminal while the lab is not ready', async () => {
    current = lab();
    await mount();
    expect(term.mounts).toBe(0);
  });

  it('moves focus to Stop when the terminal says to leave', async () => {
    current = up();
    await mount();
    await act(async () => term.props?.onLeave());
    expect(document.activeElement).toBe(button('Stop'));
  });

  it('keeps focus where it is when a ready lab becomes running', async () => {
    current = up();
    await mount();
    const box = document.createElement('input');
    container.append(box);
    box.focus();
    current = up({ state: 'running', quota_ends_at: '2027-01-20T15:40:00Z' });
    await act(async () => FakeES.all.at(-1)!.emit('machine', '{"id":"l1","state":"running"}'));
    await until(() => reads() >= 2, 400);
    expect(document.activeElement).toBe(box);
  });

  it('warns about idle and about the hours in a polite live region', async () => {
    const soon = (min: number) => new Date(Date.now() + min * 60_000).toISOString();
    current = up({ state: 'running', idle_stop_at: soon(2), quota_ends_at: soon(8) });
    await mount();
    const region = container.querySelector('[role=status][aria-live=polite].flex');
    expect(region?.textContent).toMatch(/Nothing typed for a while\. This machine stops at \d{2}:\d{2} unless you type\./);
    expect(region?.textContent).toMatch(/Your hosted hours run out at \d{2}:\d{2}\. The machine stops then\./);
  });

  it('shows no warning far from the stop', async () => {
    current = up({ state: 'running', idle_stop_at: new Date(Date.now() + 14 * 60_000).toISOString() });
    await mount();
    expect(text()).not.toContain('Nothing typed');
  });

  it('reads the lab again when the terminal reports the machine ended', async () => {
    current = up();
    await mount();
    const before = reads();
    current = ended('idle');
    await act(async () => term.props?.onStatus?.({ kind: 'ended', reason: 'idle' }));
    await until(() => reads() > before);
    await until(() => text().includes('It stopped after 15 minutes without typing.'));
  });
});

describe('H1 ended by idle or quota', () => {
  it('idle keeps the stopped text and offers Start again', async () => {
    current = ended('idle');
    await mount();
    expect(text()).toContain('Your machine has stopped.');
    expect(text()).toContain('It stopped after 15 minutes without typing. Your work in the repo is safe.');
    expect(button('Start again')).toBeDefined();
  });

  it('quota names the month and the reset date and offers no Start again', async () => {
    current = ended('quota');
    meBody = { ...me, quota: { ...quota, state: 'out', left_s: 0 } };
    await mount();
    expect(text()).toContain('You have used your hosted hours for January. They reset on 1 February. Local labs on your own computer have no limit.');
    expect(button('Start again')).toBeUndefined();
    expect(live()).toBe('Your machine has stopped.');
  });
});

describe('H1 ended', () => {
  it('says the work is safe and starts the same ticket again', async () => {
    current = ended('stopped');
    await mount();
    expect(text()).toContain('Your machine has stopped.');
    expect(text()).toContain('Your work in the repo is safe.');
    next = { status: 202, body: { lab: lab({ state: 'queued', queue_position: 1 }, ['waiting', 'waiting', 'waiting', 'waiting']) } };
    await click(button('Start again'));
    const post = calls.find((c) => c.method === 'POST')!;
    expect(post.url).toBe('/v1/labs');
    expect(JSON.parse(post.body!)).toEqual({ item_id: 'support-l1/perms-03' });
    await until(() => text().includes('You are number 1 in line'));
  });

  it('names the 90 minute limit when it expired', async () => {
    current = ended('expired');
    await mount();
    expect(text()).toContain('It reached its 90 minute limit.');
  });

  it('offers no Start again while hosted_open is false', async () => {
    meBody = { ...me, hosted_open: false };
    current = ended('stopped');
    await mount();
    expect(button('Start again')).toBeUndefined();
    expect(text()).toContain('Hosted labs are coming soon.');
  });

  it('shows the running lab when Start again meets lab_open, and says why', async () => {
    current = ended('stopped');
    await mount();
    current = lab();
    next = { status: 409, body: { error: 'lab_open', item_id: 'other/ticket' } };
    await click(button('Start again'));
    await until(() => h1().textContent === 'Getting your machine ready');
  });

  it('words a refused start inline and keeps the button', async () => {
    current = ended('stopped');
    await mount();
    next = { status: 429, body: { error: 'rate_limited' } };
    await click(button('Start again'));
    await until(() => text().includes('several machines in a row'));
    expect(button('Start again')?.disabled).toBe(false);
  });

  it('words a start refused with hours_used with the month and reset date', async () => {
    current = ended('stopped');
    meBody = { ...me, quota: { ...quota, state: 'out', left_s: 0 } };
    await mount();
    next = { status: 403, body: { error: 'hours_used', resets_at: '2027-02-01T00:00:00Z' } };
    await click(button('Start again'));
    await until(() => text().includes('You have used your hosted hours for January. They reset on 1 February.'));
  });
});

describe('H1 failed', () => {
  it('setup: says it is on our side, opens the report form for the ticket, and can try again', async () => {
    current = ended('setup', 'failed');
    await mount();
    expect(text()).toContain("This ticket's setup failed on our side.");
    expect(button('Try again')).toBeDefined();
    await click(button('Report'));
    expect(container.querySelector('[role=dialog]')).not.toBeNull();
  });

  it.each([
    ['start_failed', 'The machine did not start.'],
    ['lost', 'The machine did not start.'],
    ['queue_timeout', 'No machine freed up in 30 minutes.'],
  ])('%s: says %s and offers Try again but no Report', async (reason, words) => {
    current = ended(reason, 'failed');
    await mount();
    expect(text()).toContain(words);
    expect(button('Try again')).toBeDefined();
    expect(button('Report')).toBeUndefined();
    expect(live()).toBe(words);
  });

  it('hides Try again while hosted_open is false', async () => {
    meBody = { ...me, hosted_open: false };
    current = ended('start_failed', 'failed');
    await mount();
    expect(button('Try again')).toBeUndefined();
  });
});

describe('live updates', () => {
  it('refetches on a machine event, debounced, and shows the new step', async () => {
    current = lab();
    await mount();
    const before = reads();
    current = lab({}, ['done', 'done', 'done', 'active']);
    await act(async () => {
      FakeES.all.at(-1)!.emit('machine', JSON.stringify({ id: 'l1', state: 'preparing' }));
      FakeES.all.at(-1)!.emit('machine', JSON.stringify({ id: 'l1', state: 'preparing' }));
    });
    await until(() => text().includes('3 of 4 steps'), 400);
    expect(reads() - before).toBe(1);
  });

  it('announces a step change in the live region and lands focus on the heading when the state changes', async () => {
    current = lab();
    await mount();
    expect(live()).toBe('Step 3 of 4: Breaking the server (on purpose).');
    expect(document.activeElement).not.toBe(h1());
    current = lab({}, ['done', 'done', 'done', 'active']);
    await act(async () => FakeES.all.at(-1)!.emit('machine', '{"id":"l1","state":"preparing"}'));
    await until(() => live() === 'Step 4 of 4: Connecting your terminal.', 400);
    // Same state: the reader hears the step and focus stays put.
    expect(document.activeElement).not.toBe(h1());
    current = lab({ state: 'ready', expires_at: '2026-12-01T14:32:00Z' }, ['done', 'done', 'done', 'done']);
    await act(async () => FakeES.all.at(-1)!.emit('machine', '{"id":"l1","state":"ready"}'));
    await until(() => live() === 'Your machine is ready.', 400);
    expect(document.activeElement).toBe(h1());
    expect(h1().getAttribute('tabindex')).toBe('-1');
  });

  it('refetches when the stream says ready (every open) so a missed event is caught', async () => {
    current = lab();
    await mount();
    const before = reads();
    await act(async () => FakeES.all.at(-1)!.emit('ready'));
    await until(() => reads() > before);
  });

  it('falls back to polling every 10 s when there is no stream', async () => {
    vi.stubGlobal('EventSource', undefined);
    vi.useFakeTimers({ shouldAdvanceTime: true });
    current = lab();
    await mount();
    const before = reads();
    current = lab({}, ['done', 'done', 'done', 'active']);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_500);
    });
    await until(() => text().includes('3 of 4 steps'), 50);
    expect(reads()).toBeGreaterThan(before);
  });
});

describe('signed out', () => {
  it('sends a 401 on the read to sign-in', async () => {
    labStatus = 401;
    router = createMemoryRouter(routes, { initialEntries: ['/lab'] });
    await act(async () => {
      root.render(
        <QueryClientProvider client={new QueryClient()}>
          <RouterProvider router={router} />
        </QueryClientProvider>,
      );
    });
    await until(() => router.state.location.pathname === '/signin');
  });
});
