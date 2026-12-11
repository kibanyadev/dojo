// @vitest-environment jsdom
import { act, useEffect } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { routes } from '../../routes';
import { examPollInterval, type ExamAttempt, type ExamCheck, type ExamRules } from '../../lib/exam';
import type { StepState } from '../../lib/lab';
import { resetReadBlock } from '../../lib/read';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const term = vi.hoisted(() => ({ props: [] as { path?: string; label: string; onLeave: () => void }[], mounts: 0 }));
vi.mock('../../components/LazyTerminal', () => ({
  LazyTerminal: (p: (typeof term.props)[number]) => {
    term.props.push(p);
    useEffect(() => {
      term.mounts += 1;
    }, []);
    return <div data-testid="terminal">{p.label}</div>;
  },
}));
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
  term.props = [];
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

  it('sends one Start for a double click', async () => {
    reply['POST /v1/exams/current/start'] = { status: 202, body: { attempt: attempt({ state: 'preparing' }) } };
    await mount('/exam/support-l1');
    await click(container.querySelector('input[type=checkbox]')!);
    const start = button('Start the exam')!;
    await act(async () => {
      start.click();
      start.click();
    });
    await until(() => router.state.location.pathname === '/exam/support-l1/machine');
    expect(posts('/v1/exams/current/start')).toHaveLength(1);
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

const iso = (ms: number) => new Date(ms).toISOString();
const dayParts = [
  {
    code: 'ticket', title: 'A ticket from Javi', from: { name: 'Javi', role: 'Reception' }, body: 'The printer stopped taking jobs.',
    items: [{ code: 'fixes', kind: 'machine', title: 'The fixes, checked on the machine' }, { code: 'reply', kind: 'rubric', title: 'Your reply to Javi', body: '' }],
  },
  { code: 'brief', title: 'A vague brief from Lucía', from: { name: 'Lucía', role: 'Marketing' }, body: 'Make the drive better.', items: [{ code: 'brief', kind: 'rubric', title: 'Your questions on the brief', body: 'Better for whom?', saved_at: '2026-12-05T10:42:00Z' }] },
];
const running = (leftS: number, over: Partial<ExamAttempt> = {}) => {
  const t = Date.now();
  return attempt({
    state: 'running', preflight: undefined, machine: undefined, parts: dayParts as ExamAttempt['parts'], server_now: iso(t),
    clock: { started_at: iso(t - 3_600_000), deadline: iso(t + leftS * 1000), paused_at: null, pause_used: false, pause_s: 900, pause_ends_at: null },
    ...over,
  });
};
const pausedAttempt = () => {
  const t = Date.now();
  const at = t - 220_000;
  return attempt({
    state: 'paused', preflight: undefined, machine: undefined, server_now: iso(t),
    clock: { started_at: iso(t - 7_200_000), deadline: iso(at + 4360_000), paused_at: iso(at), pause_used: true, pause_s: 900, pause_ends_at: iso(at + 900_000) },
  });
};
const timer = () => container.querySelector('[role=timer]')?.textContent ?? '';
const textareas = () => [...container.querySelectorAll('textarea')];
function type(el: HTMLTextAreaElement, value: string) {
  Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')!.set!.call(el, value);
  el.dispatchEvent(new Event('input', { bubbles: true }));
}

describe('R3 work day', () => {
  it('shows the part, the message and the answer boxes, with the clock from the server deadline', async () => {
    currentAttempt = running(2 * 3600 + 40 * 60 + 12);
    await mount('/exam/support-l1/day');
    expect(container.querySelector('h1')?.textContent).toBe('A ticket from Javi');
    expect(text()).toContain('Javi · Reception');
    expect(text()).toContain('The printer stopped taking jobs.');
    expect(text()).toContain('Your reply to Javi');
    expect(text()).toContain('dojo exam');
    expect(timer()).toMatch(/^2:40:(0\d|1[0-2])$/);
    expect(container.querySelector('header')?.textContent).toContain('A vague brief from Lucía');
    expect(text()).toContain('1 of 2 done');
    expect(text()).toContain('Saved ');
    expect(text()).toContain('Pause · 1 left');
  });

  it('names extra time', async () => {
    currentAttempt = running(3600, { time_factor: 1.5 });
    await mount('/exam/support-l1/day');
    expect(text()).toContain('Extra time on · 4:30');
  });

  it('shows the pause dialog with the clock frozen and the pause left, and resumes', async () => {
    currentAttempt = pausedAttempt();
    reply['POST /v1/exams/current/resume'] = { status: 200, body: { attempt: running(4360) } };
    await mount('/exam/support-l1/day', () => container.querySelector('[role=dialog]') !== null);
    const dialog = container.querySelector('[role=dialog]')!;
    expect(dialog.textContent).toContain('Exam paused');
    expect(dialog.textContent).toContain('1:12:40');
    expect(dialog.textContent).toMatch(/11:(20|19) of its 15:00 left/);
    expect(container.querySelector('header')?.textContent).toContain('paused');
    await click(button('Resume the exam'));
    await until(() => container.querySelector('[role=dialog]') === null);
    expect(posts('/v1/exams/current/resume')).toHaveLength(1);
    expect(timer()).toMatch(/^1:12:/);
  });

  it('pauses once, keeps the boxes and turns them read-only', async () => {
    currentAttempt = running(3600);
    reply['POST /v1/exams/current/pause'] = { status: 200, body: { attempt: pausedAttempt() } };
    await mount('/exam/support-l1/day');
    const pause = button('Pause')!;
    await act(async () => {
      pause.click();
      pause.click();
    });
    await until(() => container.querySelector('[role=dialog]') !== null);
    expect(posts('/v1/exams/current/pause')).toHaveLength(1);
    expect(textareas().length).toBeGreaterThan(0);
    expect(textareas().every((t) => t.readOnly)).toBe(true);
  });

  it.each([[540, '10 minutes left'], [290, '5 minutes left']])('warns in words at %i seconds left and lets the learner dismiss it', async (left, words) => {
    currentAttempt = running(left);
    await mount('/exam/support-l1/day');
    expect([...container.querySelectorAll('[role=status]')].some((e) => e.textContent?.includes(words))).toBe(true);
    expect(text()).toContain(words);
    await click(button('Dismiss'));
    expect(text()).not.toContain(words);
  });

  it('hides the clock on request and keeps the warnings', async () => {
    currentAttempt = running(540);
    await mount('/exam/support-l1/day');
    await click(button('Hide clock'));
    expect(container.querySelector('[role=timer]')).toBeNull();
    expect(container.querySelector('header')?.textContent).toContain('Clock hidden');
    expect(text()).toContain('10 minutes left');
    await click(button('Show clock'));
    expect(timer()).toMatch(/^0:09:/);
  });

  it('says time is up and looks again for the submit', async () => {
    currentAttempt = running(0);
    await mount('/exam/support-l1/day');
    expect(text()).toContain('Time is up.');
    expect(textareas().every((t) => t.readOnly)).toBe(true);
  });

  it('saves a box when focus leaves it and shows when', async () => {
    currentAttempt = running(3600);
    reply['PUT /v1/exams/current/answers/reply'] = { status: 200, body: { saved_at: '2026-12-05T10:50:00Z' } };
    await mount('/exam/support-l1/day');
    await act(async () => type(textareas()[0]!, 'Hi Javi, the queue was stuck.'));
    expect(posts('/v1/exams/current/answers/reply')).toHaveLength(0);
    await act(async () => textareas()[0]!.dispatchEvent(new FocusEvent('focusout', { bubbles: true })));
    await until(() => posts('/v1/exams/current/answers/reply').length === 1);
    expect(posts('/v1/exams/current/answers/reply')[0]?.body).toBe('{"body":"Hi Javi, the queue was stuck."}');
    await until(() => /Saved \d\d:\d\d/.test(container.querySelector('textarea + [role=status]')?.textContent ?? ''));
  });

  it('says an answer is too long past 24,576 bytes and does not save it', async () => {
    currentAttempt = running(3600);
    await mount('/exam/support-l1/day');
    await act(async () => type(textareas()[0]!, '世'.repeat(8193)));
    expect(container.querySelector('textarea + [role=status]')?.textContent).toBe('This answer is too long to save. Shorten it.');
    await act(async () => textareas()[0]!.dispatchEvent(new FocusEvent('focusout', { bubbles: true })));
    expect(posts('/v1/exams/current/answers/reply')).toHaveLength(0);
    await act(async () => type(textareas()[0]!, '世'.repeat(8192)));
    expect(container.querySelector('textarea + [role=status]')?.textContent).not.toContain('too long');
  });

  it('saves once, two seconds after typing stops', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      currentAttempt = running(3600);
      reply['PUT /v1/exams/current/answers/reply'] = { status: 200, body: { saved_at: '2026-12-05T10:50:00Z' } };
      await mount('/exam/support-l1/day');
      await act(async () => type(textareas()[0]!, 'Hi'));
      await act(async () => vi.advanceTimersByTime(1500));
      await act(async () => type(textareas()[0]!, 'Hi Javi'));
      await act(async () => vi.advanceTimersByTime(1500));
      expect(posts('/v1/exams/current/answers/reply')).toHaveLength(0);
      await act(async () => vi.advanceTimersByTime(600));
      await until(() => posts('/v1/exams/current/answers/reply').length === 1);
      expect(posts('/v1/exams/current/answers/reply')[0]?.body).toBe('{"body":"Hi Javi"}');
    } finally {
      vi.useRealTimers();
    }
  });

  it('opens the first undone part by default', async () => {
    currentAttempt = running(3600);
    await mount('/exam/support-l1/day');
    expect(container.querySelector('h1')?.textContent).toBe('A ticket from Javi');
    expect(text()).toContain('part 1 of 2');
  });

  it('keeps the part open and the focus in the box while the answer autosaves', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const empty = dayParts.map((p) => ({ ...p, items: p.items.map((i) => ({ ...i, body: '', saved_at: undefined })) }));
      currentAttempt = running(3600, { parts: empty as ExamAttempt['parts'] });
      reply['PUT /v1/exams/current/answers/reply'] = { status: 200, body: { saved_at: '2026-12-05T10:50:00Z' } };
      await mount('/exam/support-l1/day');
      const box = textareas()[0]!;
      box.focus();
      await act(async () => type(box, 'H'));
      await act(async () => vi.advanceTimersByTime(2100));
      await until(() => posts('/v1/exams/current/answers/reply').length === 1);
      await act(async () => type(box, 'Hi Javi'));
      await act(async () => vi.advanceTimersByTime(2100));
      await until(() => posts('/v1/exams/current/answers/reply').length === 2);
      expect(container.querySelector('h1')?.textContent).toBe('A ticket from Javi');
      expect(textareas()[0]).toBe(box);
      expect(document.activeElement).toBe(box);
      const sent = posts('/v1/exams/current/answers/reply');
      expect(sent[sent.length - 1]?.body).toBe('{"body":"Hi Javi"}');
    } finally {
      vi.useRealTimers();
    }
  });

  it('stops editing and reads the attempt again on exam_not_running', async () => {
    currentAttempt = running(3600);
    reply['PUT /v1/exams/current/answers/reply'] = { status: 409, body: { error: 'exam_not_running' } };
    await mount('/exam/support-l1/day');
    const before = calls.filter((c) => c.url === '/v1/exams/current').length;
    await act(async () => type(textareas()[0]!, 'late'));
    await act(async () => textareas()[0]!.dispatchEvent(new FocusEvent('focusout', { bubbles: true })));
    await until(() => text().includes('no longer running'));
    expect(textareas().every((t) => t.readOnly)).toBe(true);
    await until(() => calls.filter((c) => c.url === '/v1/exams/current').length > before);
  });

  it('asks before leaving and says what happens to the clock', async () => {
    currentAttempt = running(3600);
    await mount('/exam/support-l1/day');
    await click(button('Leave'));
    const dialog = container.querySelector('[role=dialog]')!;
    expect(dialog.textContent).toContain('Your attempt counts.');
    expect(dialog.textContent).toContain('The clock keeps running while you are away');
    await click(button('Stay in the exam'));
    expect(container.querySelector('[role=dialog]')).toBeNull();
    await click(button('Leave'));
    await click(button('Leave, the clock keeps running'));
    await until(() => router.state.location.pathname === '/today');
  });

  it('opens the browser terminal on the exam route, and not on a phone, while paused or after time is up', async () => {
    currentAttempt = running(3600);
    await mount('/exam/support-l1/day');
    expect(container.querySelector('[data-testid=terminal]')?.textContent).toBe('Exam machine, no internet');
    expect(term.props.at(-1)?.path).toBe('/v1/exams/current/terminal');
    expect(text()).toContain('connects to this same machine');
    act(() => root.unmount());
    root = createRoot(container);
    for (const [attemptNow, onPhone] of [[running(3600), true], [pausedAttempt(), false], [running(0), false]] as const) {
      term.props = [];
      phone = onPhone;
      currentAttempt = attemptNow;
      await mount('/exam/support-l1/day', () => container.querySelector('h1') !== null || container.querySelector('[role=dialog]') !== null || text().includes('Time is up'));
      expect(container.querySelector('[data-testid=terminal]')).toBeNull();
      expect(term.props).toHaveLength(0);
      act(() => root.unmount());
      root = createRoot(container);
    }
  });

  it('says the work day needs a computer on a phone', async () => {
    phone = true;
    currentAttempt = running(3600);
    await mount('/exam/support-l1/day');
    expect(text()).toContain('Your clock is running. Open this page on a computer');
    expect(text()).toContain('Submit the exam');
  });

  it('lists the parts in the confirm, flushes drafts first and submits once', async () => {
    currentAttempt = running(3600);
    reply['PUT /v1/exams/current/answers/reply'] = { status: 200, body: { saved_at: '2026-12-05T10:50:00Z' } };
    reply['POST /v1/exams/current/submit'] = { status: 200, body: { attempt: attempt({ state: 'submitted' }) } };
    await mount('/exam/support-l1/day');
    await act(async () => type(textareas()[0]!, 'Hi Javi'));
    await click(button('Submit the exam'));
    const dialog = container.querySelector('[role=dialog]')!;
    expect(dialog.textContent).toContain('Submit the exam?');
    expect(dialog.textContent).toContain('A ticket from Javi · answered');
    expect(dialog.textContent).toContain('A vague brief from Lucía · answered');
    const confirm = [...dialog.querySelectorAll('button')].find((b) => b.textContent === 'Submit the exam')!;
    await act(async () => {
      confirm.click();
      confirm.click();
    });
    await until(() => router.state.location.pathname === '/exam/support-l1/result');
    expect(posts('/v1/exams/current/submit')).toHaveLength(1);
    expect(posts('/v1/exams/current/submit')[0]?.body).toBe('{"confirm":true}');
    const order = calls.filter((c) => c.method !== 'GET').map((c) => c.url);
    expect(order.indexOf('/v1/exams/current/answers/reply')).toBeLessThan(order.indexOf('/v1/exams/current/submit'));
  });

  it('keeps working when the confirm is canceled', async () => {
    currentAttempt = running(3600);
    await mount('/exam/support-l1/day');
    await click(button('Submit the exam'));
    expect(container.querySelector('[role=dialog]')?.textContent).toContain('A ticket from Javi · you have not started it');
    await click(button('Cancel, keep working'));
    expect(container.querySelector('[role=dialog]')).toBeNull();
    expect(posts('/v1/exams/current/submit')).toHaveLength(0);
  });

  it('shows the lost copy on exam_machine_lost and sends the learner to start again', async () => {
    currentAttempt = running(3600);
    reply['POST /v1/exams/current/submit'] = { status: 409, body: { error: 'exam_machine_lost' } };
    await mount('/exam/support-l1/day');
    await click(button('Submit the exam'));
    await click([...container.querySelectorAll('[role=dialog] button')].find((b) => b.textContent === 'Submit the exam') as HTMLButtonElement);
    await until(() => text().includes('Your exam machine stopped working'));
    expect(text()).toContain('This attempt does not count. You can start again now.');
    expect(textareas().every((t) => t.readOnly)).toBe(true);
    currentAttempt = attempt({ state: 'lost' });
    await click(button('Start again'));
    expect(router.state.location.pathname).toBe('/exam/support-l1');
  });

  it('says the exam is not running on exam_not_running and reads the attempt again', async () => {
    currentAttempt = running(3600);
    reply['POST /v1/exams/current/submit'] = { status: 409, body: { error: 'exam_not_running' } };
    await mount('/exam/support-l1/day');
    const before = calls.filter((c) => c.url === '/v1/exams/current').length;
    await click(button('Submit the exam'));
    await click([...container.querySelectorAll('[role=dialog] button')].find((b) => b.textContent === 'Submit the exam') as HTMLButtonElement);
    await until(() => text().includes('The exam is not running.'));
    await until(() => calls.filter((c) => c.url === '/v1/exams/current').length > before);
  });

  it.each([['preparing', '/exam/support-l1/machine'], ['submitted', '/exam/support-l1/result'], ['grade_pending', '/exam/support-l1/result'], ['voided', '/exam/support-l1/result'], ['lost', '/exam/support-l1/result'], ['preflight', '/exam/support-l1']])('sends a %s attempt to %s', async (state, to) => {
    currentAttempt = attempt({ state });
    await mount('/exam/support-l1/day', () => router.state.location.pathname === to);
    expect(router.state.location.pathname).toBe(to);
  });
});

describe('R3 before the clock starts', () => {
  const machine = (state: 'ready' | 'preparing') => ({ state, steps: steps(state === 'ready' ? ['done', 'done', 'done', 'done'] : ['done', 'active', 'waiting', 'waiting']), ready_at: state === 'ready' ? '2027-02-14T10:00:00Z' : null, end_reason: null });
  const notStarted = (state: 'ready' | 'preparing' = 'ready') => attempt({ state: 'preparing', preflight: undefined, machine: machine(state), clock: { started_at: null, deadline: null, paused_at: null, pause_used: false, pause_s: 900, pause_ends_at: null } });

  it('opens the work day with the clock not started and the terminal when the machine is ready', async () => {
    currentAttempt = notStarted();
    await mount('/exam/support-l1/day');
    expect(router.state.location.pathname).toBe('/exam/support-l1/day');
    expect(text()).toContain('clock not started');
    expect(text()).toContain('Connecting starts the clock.');
    expect(container.querySelector('header')?.textContent).toContain('3:00:00');
    expect(container.querySelector('[role=timer]')).toBeNull();
    expect(container.querySelector('[data-testid=terminal]')?.textContent).toBe('Exam machine, no internet');
    expect(term.props.at(-1)?.path).toBe('/v1/exams/current/terminal');
    expect(text()).not.toContain('NaN');
    expect(button('Pause')).toBeUndefined();
    expect(button('Submit the exam')).toBeUndefined();
  });

  it('says the work day needs a computer on a phone, and opens no terminal', async () => {
    phone = true;
    currentAttempt = notStarted();
    await mount('/exam/support-l1/day');
    expect(text()).toContain('The work day needs a computer. Open this page on one. Your clock has not started.');
    expect(container.querySelector('[data-testid=terminal]')).toBeNull();
  });

  it('keeps sending the learner to the machine page while the machine is preparing', async () => {
    currentAttempt = notStarted('preparing');
    await mount('/exam/support-l1/day', () => router.state.location.pathname === '/exam/support-l1/machine');
    expect(router.state.location.pathname).toBe('/exam/support-l1/machine');
  });

  it('turns into the running work day in place once the clock starts', async () => {
    currentAttempt = notStarted();
    await mount('/exam/support-l1/day');
    await until(() => FakeES.all.length > 0);
    const mounts = term.mounts;
    const first = container.querySelector('[data-testid=terminal]');
    currentAttempt = running(3600);
    act(() => FakeES.all[0]!.emit('exam'));
    await until(() => timer() !== '', 400);
    expect(container.querySelector('[data-testid=terminal]')).toBe(first);
    expect(term.mounts).toBe(mounts);
    expect(container.querySelector('p[role=status].sr-only')?.textContent).toBe('The clock is running.');
    expect(router.state.location.pathname).toBe('/exam/support-l1/day');
    expect(timer()).toMatch(/^(0:59:5\d|1:00:0[01])$/);
    expect(text()).toContain('The printer stopped taking jobs.');
    expect(text()).not.toContain('clock not started');
  });

  it('keeps the same terminal across the clock start when the machine item has another code', async () => {
    currentAttempt = notStarted();
    await mount('/exam/support-l1/day');
    await until(() => FakeES.all.length > 0);
    const mounts = term.mounts;
    const first = container.querySelector('[data-testid=terminal]');
    const parts = [{ ...dayParts[0]!, items: [{ code: 'shell', kind: 'machine', title: 'The shell' }, ...dayParts[0]!.items.filter((i) => i.kind === 'rubric')] }, dayParts[1]!];
    currentAttempt = running(3600, { parts: parts as ExamAttempt['parts'] });
    act(() => FakeES.all[0]!.emit('exam'));
    await until(() => timer() !== '', 400);
    expect(text()).toContain('The shell');
    expect(container.querySelector('[data-testid=terminal]')).toBe(first);
    expect(term.mounts).toBe(mounts);
  });

  it('polls while the machine is ready and the clock is not started', () => {
    expect(examPollInterval(notStarted())).toBe(3000);
    expect(examPollInterval(notStarted('preparing'))).toBe(false);
  });
});

describe('R3 submit carry-overs', () => {
  const confirm = () => [...container.querySelectorAll('[role=dialog] button')].find((b) => b.textContent === 'Submit the exam') as HTMLButtonElement;

  it('aborts the submit and keeps the confirm open while a box is not saved', async () => {
    currentAttempt = running(3600);
    reply['PUT /v1/exams/current/answers/reply'] = { status: 500, body: { error: 'server_error' } };
    await mount('/exam/support-l1/day');
    await act(async () => type(textareas()[0]!, 'Hi Javi'));
    await click(button('Submit the exam'));
    await click(confirm());
    await until(() => text().includes('Some answers are not saved yet. Wait until every box says Saved'));
    expect(posts('/v1/exams/current/submit')).toHaveLength(0);
    expect(container.querySelector('[role=dialog]')).not.toBeNull();
  });

  it('closes the confirm when the attempt is paused meanwhile', async () => {
    currentAttempt = running(3600);
    await mount('/exam/support-l1/day');
    await click(button('Submit the exam'));
    expect(container.querySelector('[role=dialog]')?.textContent).toContain('Submit the exam?');
    currentAttempt = pausedAttempt();
    await act(async () => FakeES.all.forEach((es) => es.emit('exam')));
    await until(() => text().includes('Exam paused'));
    expect(text()).not.toContain('Submit the exam?');
  });
});

describe('L6 defend, the waits and the ends', () => {
  const submitted = (over: Partial<ExamAttempt> = {}) => {
    const t = Date.now();
    return attempt({
      state: 'submitted', preflight: undefined, machine: undefined, server_now: iso(t), submitted_at: iso(t - 60_000),
      defend: { questions: ['Why the queue?', 'Why Lucía?', 'Why rotate?'], answers: ['kept draft', '', ''], closes_at: iso(t + 25 * 60_000), closed: false },
      ...over,
    });
  };

  it('shows the three questions with saved drafts, saves a draft and sends the answers', async () => {
    currentAttempt = submitted();
    reply['PUT /v1/exams/current/defend/2'] = { status: 200, body: { saved_at: '2026-12-05T10:50:00Z' } };
    reply['POST /v1/exams/current/defend/close'] = { status: 200, body: { attempt: submitted({ defend: { questions: ['a', 'b', 'c'], answers: ['kept draft', 'x', ''], closes_at: iso(Date.now() + 1000), closed: true } }) } };
    await mount('/exam/support-l1/result');
    expect(container.querySelector('h1')?.textContent).toBe('Defend the why.');
    expect(text()).toContain('Why rotate?');
    expect(textareas().map((t) => t.value)).toEqual(['kept draft', '', '']);
    expect(text()).toContain('feedback only');
    await act(async () => type(textareas()[1]!, 'x'));
    await act(async () => textareas()[1]!.dispatchEvent(new FocusEvent('focusout', { bubbles: true })));
    await until(() => posts('/v1/exams/current/defend/2').length === 1);
    expect(posts('/v1/exams/current/defend/2')[0]?.body).toBe('{"answer":"x"}');
    await click(button('Send answers'));
    await until(() => text().includes('Submitted. Checking your work.'));
    expect(posts('/v1/exams/current/defend/close')[0]?.body).toBe('{"skipped":false}');
  });

  it('skips with skipped true', async () => {
    currentAttempt = submitted();
    reply['POST /v1/exams/current/defend/close'] = { status: 200, body: { attempt: submitted({ defend: { questions: ['a', 'b', 'c'], answers: ['', '', ''], closes_at: iso(Date.now()), closed: true } }) } };
    await mount('/exam/support-l1/result');
    await click(button('Skip'));
    await until(() => text().includes('Skipped. Feedback only'));
    expect(posts('/v1/exams/current/defend/close')[0]?.body).toBe('{"skipped":true}');
  });

  it('locks the boxes once closes_at has passed even while closed is still false', async () => {
    const t = Date.now();
    currentAttempt = submitted({ defend: { questions: ['a', 'b', 'c'], answers: ['', '', ''], closes_at: iso(t - 1000), closed: false } });
    await mount('/exam/support-l1/result');
    expect(text()).toContain('The time to answer is over.');
    expect(textareas().every((x) => x.readOnly)).toBe(true);
    expect(button('Send answers')?.disabled).toBe(true);
  });

  it('says so and reloads on defend_closed', async () => {
    currentAttempt = submitted();
    reply['POST /v1/exams/current/defend/close'] = { status: 409, body: { error: 'defend_closed' } };
    await mount('/exam/support-l1/result');
    await click(button('Send answers'));
    await until(() => text().includes('The time to answer is over. Reloading.'));
  });

  it('waits on a closed defend, and says a person checks a pass in grade_pending', async () => {
    currentAttempt = submitted({ defend: { questions: ['a', 'b', 'c'], answers: ['', '', ''], closes_at: iso(Date.now()), closed: true } });
    await mount('/exam/support-l1/result');
    expect(text()).toContain('Submitted. Checking your work.');
    expect(text()).not.toContain('A person checks your pass');
    currentAttempt = attempt({ state: 'grade_pending', preflight: undefined, machine: undefined, server_now: iso(Date.now()), result: { result: 'pending' } });
    await act(async () => FakeES.all.forEach((es) => es.emit('exam')));
    await until(() => text().includes('Submitted. Checking your pass.'));
    expect(text()).toContain('A person checks your pass');
    expect(text()).toContain('I read it myself');
  });

  it('shows the lost copy with a way to start again', async () => {
    currentAttempt = attempt({ state: 'lost', preflight: undefined, machine: undefined, result: { result: 'not_counted', lost_at: iso(Date.now()) } });
    await mount('/exam/support-l1/result');
    expect(text()).toContain('This attempt does not count. You can start again now.');
    expect(container.querySelector('a[href="/exam/support-l1"]')?.textContent).toBe('Start again');
  });

  it('shows voided as not counting, with the inbox', async () => {
    currentAttempt = attempt({ state: 'voided', preflight: undefined, machine: undefined, result: { result: 'voided' } });
    await mount('/exam/support-l1/result');
    expect(container.querySelector('h1')?.textContent).toBe('This attempt was voided.');
    expect(text()).toContain('It does not count');
    expect(container.querySelector('a[href="/inbox"]')).not.toBeNull();
  });
});
