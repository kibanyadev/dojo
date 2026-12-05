// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { routes } from '../../routes';
import type { ExamAttempt, ExamCheck, ExamRules } from '../../lib/exam';
import type { StepState } from '../../lib/lab';
import { resetReadBlock } from '../../lib/read';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let phone = false;
class FakeES {
  static all: FakeES[] = [];
  readyState = 1;
  onerror: (() => void) | null = null;
  private listeners = new Map<string, ((e: { data: string }) => void)[]>();
  constructor(readonly url: string) {
    FakeES.all.push(this);
  }
  addEventListener(name: string, fn: (e: { data: string }) => void) {
    this.listeners.set(name, [...(this.listeners.get(name) ?? []), fn]);
  }
  close() {}
  emit(name: string) {
    this.listeners.get(name)?.forEach((fn) => fn({ data: '{}' }));
  }
}

const me = { id: '1', username: 'irene', github_login: 'irene-gh', email: null, language: 'en', usage_stats: true, analytics_consent: null, hosted_open: true };
const parts = [
  { code: 'ticket', title: 'A ticket from Javi' },
  { code: 'brief', title: 'A vague brief from Lucía' },
  { code: 'incident', title: 'An incident' },
  { code: 'handoff', title: 'The handoff' },
];
const rules = (over: Partial<ExamRules> = {}): ExamRules => ({
  role: 'support-l1', title: 'Support L1', ready: true, duration_s: 10800, pause_s: 900, pass_items: 4, items_total: 5, time_factor: 1, parts,
  test_out_allowed: true, can_start: true, reasons: [], passed: false, current: null, ...over,
});
const serverOk: ExamCheck[] = [{ id: 'rules', status: 'ok' }, { id: 'hosted_lab', status: 'ok' }, { id: 'exam_slot', status: 'ok' }];
const unknownCli: ExamCheck[] = [{ id: 'cli_version', status: 'unknown' }, { id: 'ssh', status: 'unknown' }, { id: 'local_lab', status: 'unknown' }];
const steps = (s: [StepState, StepState, StepState, StepState]) => (['machine', 'boot', 'setup', 'key'] as const).map((id, i) => ({ id, state: s[i]! }));
const attempt = (over: Partial<ExamAttempt> = {}): ExamAttempt => ({
  id: 'a1', role: 'support-l1', role_title: 'Support L1', state: 'preflight', test_out: false, time_factor: 1, preflight: [...serverOk, ...unknownCli], machine: null, ...over,
}) as ExamAttempt;

type Call = { url: string; method: string; body: string | null };
let container: HTMLDivElement;
let root: Root;
let calls: Call[];
let rulesBody: ExamRules;
let currentAttempt: ExamAttempt | null;
let reply: Record<string, { status: number; body?: unknown }>;
let router: ReturnType<typeof createMemoryRouter>;

function stubApi() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init: RequestInit = {}) => {
      const method = (init.method ?? 'GET').toUpperCase();
      calls.push({ url, method, body: typeof init.body === 'string' ? init.body : null });
      if (url === '/v1/me') return Response.json(me);
      const canned = reply[`${method} ${url}`];
      if (canned) return canned.body === undefined ? new Response(null, { status: canned.status }) : Response.json(canned.body, { status: canned.status });
      if (url === '/v1/exams/support-l1' && method === 'GET') return Response.json(rulesBody);
      if (url === '/v1/exams/current' && method === 'GET') return Response.json({ attempt: currentAttempt });
      return Response.json({ error: 'x' }, { status: 404 });
    }),
  );
}

async function until(check: () => boolean, tries = 300) {
  for (let i = 0; i < tries && !check(); i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
  expect(check()).toBe(true);
}

async function mount(path: string, ready = () => container.querySelector('h1') !== null) {
  router = createMemoryRouter(routes, { initialEntries: [path] });
  await act(async () => {
    root.render(
      <QueryClientProvider client={new QueryClient()}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
  });
  await until(ready);
}

beforeEach(() => {
  resetReadBlock();
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
  FakeES.all = [];
  calls = [];
  reply = {};
  phone = false;
  vi.stubGlobal('matchMedia', (q: string) => ({ matches: phone, media: q, addEventListener: () => {}, removeEventListener: () => {} }));
  vi.stubGlobal('EventSource', FakeES);
  rulesBody = rules();
  currentAttempt = null;
  stubApi();
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

const text = () => container.textContent ?? '';
const button = (name: string) => [...container.querySelectorAll('button')].find((b) => b.textContent?.startsWith(name)) as HTMLButtonElement | undefined;
const click = (el: Element | undefined) => act(async () => (el as HTMLElement).click());
const posts = (url: string) => calls.filter((c) => c.method !== 'GET' && c.url === url);

describe('L6 rules', () => {
  it('shows the rules with the exam length from the API and starts a preflight attempt', async () => {
    reply['POST /v1/exams/support-l1/attempts'] = { status: 201, body: { attempt: attempt() } };
    await mount('/exam/support-l1');
    expect(container.querySelector('h1')?.textContent).toBe('Ready for a work day?');
    expect(text()).toContain('3 hours in total; you can pause once, up to 15 minutes');
    expect(text()).toContain('Four parts, five scored items. Pass 4 of 5.');
    expect(container.querySelector('header')?.textContent).toContain('3:00:00');
    expect(container.querySelector('header')?.textContent).toContain('A ticket from Javi');
    await click(button('Start the exam'));
    await until(() => text().includes('Checking your setup'));
    expect(posts('/v1/exams/support-l1/attempts')[0]?.body).toBe('{"test_out":false}');
  });

  it('counts extra time into the clock and the rule text', async () => {
    rulesBody = rules({ time_factor: 1.5 });
    await mount('/exam/support-l1');
    expect(container.querySelector('header')?.textContent).toContain('4:30:00');
    expect(text()).toContain('4 h 30 min in total');
    expect(text()).toContain('Extra time is on');
  });

  it('names each unmet rule and offers no Start', async () => {
    rulesBody = rules({ can_start: false, reasons: [{ code: 'tickets_left', count: 3 }, { code: 'retry_wait', retry_after: '2027-02-21T10:00:00Z' }] });
    await mount('/exam/support-l1');
    expect(text()).toContain('3 tickets are left before the exam.');
    expect(text()).toContain('You can try again on 21 February.');
    expect(button('Start the exam')).toBeUndefined();
    expect(button('Test out')).toBeUndefined();
  });

  it('offers Test out only when tickets are the one reason and the exam allows it', async () => {
    rulesBody = rules({ can_start: false, reasons: [{ code: 'tickets_left', count: 3 }] });
    reply['POST /v1/exams/support-l1/attempts'] = { status: 201, body: { attempt: attempt({ test_out: true }) } };
    await mount('/exam/support-l1');
    await click(button('Test out'));
    expect(posts('/v1/exams/support-l1/attempts')[0]?.body).toBe('{"test_out":true}');
  });

  it('says there is no exam for an unknown role', async () => {
    reply['GET /v1/exams/support-l1'] = { status: 404, body: { error: 'not_found' } };
    await mount('/exam/support-l1', () => container.querySelector('[role=alert]') !== null);
    expect(text()).toContain('There is no exam for this role.');
  });

  it('keeps Start off on a phone and says why', async () => {
    phone = true;
    await mount('/exam/support-l1');
    expect(text()).toContain('The work day needs a computer. Open this page on one. Your clock has not started.');
    expect(button('Start the exam')?.disabled).toBe(true);
  });
});

describe('L6 preflight', () => {
  beforeEach(() => {
    currentAttempt = attempt();
  });

  it('lists the server lines, folds the unknown CLI lines into one, and keeps Start off until the box is ticked', async () => {
    await mount('/exam/support-l1');
    expect(text()).toContain('No other labs running');
    expect(text()).toContain('An exam machine is free');
    expect(text()).toContain('Run dojo exam check in your terminal');
    expect(container.querySelectorAll('[aria-label="Copy command: dojo exam check"]')).toHaveLength(1);
    const start = button('Start the exam')!;
    expect(start.disabled).toBe(true);
    await click(container.querySelector('input[type=checkbox]')!);
    expect(button('Start the exam')!.disabled).toBe(false);
    expect(text()).toContain('I have 3 free hours for this');
  });

  it('shows CLI problems as advice and still lets the learner start', async () => {
    currentAttempt = attempt({ preflight: [...serverOk, { id: 'cli_version', status: 'warn', version: '0.3.0' }, { id: 'ssh', status: 'warn' }, { id: 'local_lab', status: 'warn' }] });
    await mount('/exam/support-l1');
    expect(text()).toContain('dojo CLI 0.3.0 is older than the exam needs');
    expect(text()).toContain('A lab is running on your computer');
    await click(container.querySelector('input[type=checkbox]')!);
    expect(button('Start the exam')!.disabled).toBe(false);
  });

  it('blocks Start while a server line fails', async () => {
    currentAttempt = attempt({ preflight: [{ id: 'rules', status: 'ok' }, { id: 'hosted_lab', status: 'failed' }, { id: 'exam_slot', status: 'ok' }, ...unknownCli] });
    await mount('/exam/support-l1');
    await click(container.querySelector('input[type=checkbox]')!);
    expect(text()).toContain('A hosted lab is running. Stop it, then start the exam');
    expect(button('Start the exam')!.disabled).toBe(true);
  });

  it('confirms the time, sends Start and moves to H1', async () => {
    reply['POST /v1/exams/current/start'] = { status: 202, body: { attempt: attempt({ state: 'preparing', machine: { state: 'preparing', steps: steps(['active', 'waiting', 'waiting', 'waiting']), ready_at: null, end_reason: null } }) } };
    await mount('/exam/support-l1');
    await click(container.querySelector('input[type=checkbox]')!);
    await click(button('Start the exam'));
    await until(() => router.state.location.pathname === '/exam/support-l1/machine');
    expect(posts('/v1/exams/current/start')[0]?.body).toBe('{"confirm_time":true}');
  });

  it.each([
    [503, { error: 'exam_full' }, 'All exam machines are in use. Try again in a few minutes. Your clock has not started.'],
    [409, { error: 'lab_open' }, 'You have a hosted lab running.'],
  ])('answers a %s on Start in words and stays on the page', async (status, body, words) => {
    reply['POST /v1/exams/current/start'] = { status, body };
    await mount('/exam/support-l1');
    await click(container.querySelector('input[type=checkbox]')!);
    await click(button('Start the exam'));
    await until(() => text().includes(words));
    expect(router.state.location.pathname).toBe('/exam/support-l1');
  });

  it('cancels the attempt on Not now and goes to the path', async () => {
    reply['DELETE /v1/exams/current'] = { status: 204 };
    await mount('/exam/support-l1');
    await click(button('Not now'));
    await until(() => router.state.location.pathname === '/path');
    expect(posts('/v1/exams/current')).toHaveLength(1);
  });

  it('refetches the attempt when the exam event arrives', async () => {
    await mount('/exam/support-l1');
    await until(() => FakeES.all.length > 0);
    const before = calls.filter((c) => c.url === '/v1/exams/current').length;
    vi.useFakeTimers();
    act(() => FakeES.all[0]!.emit('exam'));
    await act(async () => vi.advanceTimersByTimeAsync(600));
    vi.useRealTimers();
    await until(() => calls.filter((c) => c.url === '/v1/exams/current').length > before);
  });
});

describe('H1 for the exam', () => {
  const preparing = (s: [StepState, StepState, StepState, StepState]) => attempt({ state: 'preparing', preflight: undefined, machine: { state: 'preparing', steps: steps(s), ready_at: null, end_reason: null } });

  it('shows the four steps and the CLI mirror while the machine is prepared', async () => {
    currentAttempt = preparing(['done', 'done', 'active', 'waiting']);
    await mount('/exam/support-l1/machine');
    expect(container.querySelector('h1')?.textContent).toBe('Getting your machine ready');
    expect(container.querySelector('[role=progressbar]')?.getAttribute('aria-valuenow')).toBe('63');
    expect(text()).toContain('Breaking the server (on purpose)');
    expect(text()).toContain('dojo exam');
    expect(text()).toContain('Your exam clock starts when the terminal opens, not before.');
    expect(text()).toContain('Role exam');
  });

  it('cancels while preparing and returns to L6', async () => {
    currentAttempt = preparing(['active', 'waiting', 'waiting', 'waiting']);
    reply['DELETE /v1/exams/current'] = { status: 204 };
    await mount('/exam/support-l1/machine');
    await click(button('Cancel'));
    await until(() => router.state.location.pathname === '/exam/support-l1');
  });

  it('says the clock has not started when the machine failed and the attempt went back to preflight', async () => {
    currentAttempt = preparing(['done', 'active', 'waiting', 'waiting']);
    await mount('/exam/support-l1/machine');
    currentAttempt = attempt();
    await act(async () => FakeES.all[0]!.emit('ready'));
    await until(() => text().includes('The machine did not start. Your clock has not started.'));
    expect([...container.querySelectorAll('a')].find((a) => a.textContent === 'Try again')?.getAttribute('href')).toBe('/exam/support-l1');
  });

  it('opens the work day once the machine is ready', async () => {
    currentAttempt = attempt({ state: 'preparing', preflight: undefined, machine: { state: 'ready', steps: steps(['done', 'done', 'done', 'done']), ready_at: '2027-02-14T10:00:00Z', end_reason: null } });
    await mount('/exam/support-l1/machine');
    expect(container.querySelector('h1')?.textContent).toBe('Your machine is ready');
    expect(text()).toContain('The clock starts when you open the work day or connect with dojo exam, or in 15 minutes.');
    expect([...container.querySelectorAll('a')].find((a) => a.textContent === 'Open the work day')?.getAttribute('href')).toBe('/exam/support-l1/day');
  });

  it('offers no terminal on a phone', async () => {
    phone = true;
    currentAttempt = attempt({ state: 'running', preflight: undefined, machine: { state: 'running', steps: steps(['done', 'done', 'done', 'done']), ready_at: null, end_reason: null } });
    await mount('/exam/support-l1/machine');
    expect(text()).toContain('Your clock is running.');
    expect(text()).toContain('open this page on one');
    expect([...container.querySelectorAll('a')].some((a) => a.textContent === 'Open the work day')).toBe(false);
  });

  it('goes back to L6 when there is no attempt to prepare', async () => {
    await mount('/exam/support-l1/machine', () => router.state.location.pathname === '/exam/support-l1');
    expect(text()).toContain('Ready for a work day?');
  });
});
