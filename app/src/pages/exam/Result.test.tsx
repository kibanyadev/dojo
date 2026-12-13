// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { routes } from '../../routes';
import { examPollInterval, type ExamAttempt, type ExamRules } from '../../lib/exam';
import { resetReadBlock } from '../../lib/read';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const me = { id: '1', username: 'irene', github_login: 'irene-gh', email: null, language: 'en', usage_stats: true, analytics_consent: null, hosted_open: true };
const rules = (over: Partial<ExamRules> = {}): ExamRules => ({
  role: 'support-l1', title: 'Support L1', ready: true, duration_s: 10800, pause_s: 900, pass_items: 4, items_total: 5, time_factor: 1,
  parts: [{ code: 'ticket', title: 'A ticket from Javi' }], test_out_allowed: true, can_start: false, reasons: [{ code: 'retry_wait', retry_after: '2027-02-21T10:00:00Z' }], passed: false, current: null, ...over,
});
const items = [
  { code: 'fixes', title: 'The fixes', passed: false, summary: 'The space came back after a reboot.' },
  { code: 'reply', title: 'Your reply', passed: true, summary: '' },
  { code: 'brief', title: 'Your brief', passed: true, summary: '' },
  { code: 'update', title: 'Your update', passed: true, summary: '' },
  { code: 'handoff', title: 'Your handoff', passed: true, summary: '' },
];
const published = (over: Partial<ExamAttempt> = {}): ExamAttempt =>
  ({
    id: 'a1', role: 'support-l1', role_title: 'Support L1', state: 'published', test_out: false, time_factor: 1,
    result: { result: 'not_yet', items_passed: 4, pass_items: 4, published_at: '2027-02-14T10:00:00Z', retry_after: '2027-02-21T10:00:00Z', items },
    ...over,
  }) as ExamAttempt;

let container: HTMLDivElement;
let root: Root;
let calls: { url: string; method: string; body?: string }[];
let appealReply: { status: number; body: unknown };
let rulesBody: ExamRules;
let currentAttempt: ExamAttempt | null;
let router: ReturnType<typeof createMemoryRouter>;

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
  calls = [];
  appealReply = { status: 201, body: {} };
  rulesBody = rules();
  currentAttempt = null;
  vi.stubGlobal('matchMedia', (q: string) => ({ matches: false, media: q, addEventListener: () => {}, removeEventListener: () => {} }));
  vi.stubGlobal('EventSource', class { addEventListener() {} close() {} onerror = null });
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init: RequestInit = {}) => {
      const method = (init.method ?? 'GET').toUpperCase();
      calls.push({ url, method, body: typeof init.body === 'string' ? init.body : undefined });
      if (url === '/v1/me') return Response.json(me);
      if (url === '/v1/exams/support-l1') return Response.json(rulesBody);
      if (url === '/v1/exams/current' && method === 'GET') return Response.json({ attempt: currentAttempt });
      if (url === '/v1/exams/attempts/a1/appeal' && method === 'POST') return Response.json(appealReply.body, { status: appealReply.status });
      return Response.json({ error: 'x' }, { status: 404 });
    }),
  );
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

const text = () => container.textContent ?? '';

describe('L6 Not yet', () => {
  it('shows the items, what did not hold, the retry date, practice and the one-appeal rule', async () => {
    currentAttempt = published();
    await mount('/exam/support-l1/result');
    expect(container.querySelector('h1')?.textContent).toBe('Not yet.');
    expect(text()).toContain('4 of 5');
    expect(text()).toContain('fixes · The fixes.');
    expect(text()).toContain('The space came back after a reboot.');
    expect(text()).toContain('retry from 21 Feb');
    expect(text()).toContain('You need 4 of 5 items to pass.');
    expect(text()).toContain('The time to appeal is over.');
    expect(container.querySelector('a[href="/practice"]')).not.toBeNull();
    expect(container.querySelector('a[href="/exam/support-l1"]')).toBeNull();
    expect([...container.querySelectorAll('button')].some((b) => /appeal|second look/i.test(b.textContent ?? ''))).toBe(false);
  });

  it('says the appeal is with a person once appealed', async () => {
    currentAttempt = published({ state: 'appealed', appeal: { state: 'open', reason: 'The reboot test was wrong.', created_at: '2027-02-15T09:00:00Z', resolved_at: null } });
    await mount('/exam/support-l1/result');
    expect(text()).toContain('Appeal sent on 15 February. A person will review it.');
    expect(text()).toContain('The reboot test was wrong.');
    expect(container.querySelector('textarea')).toBeNull();
  });

  it('renders a server summary as text, not HTML', async () => {
    currentAttempt = published({ result: { ...published().result!, items: [{ code: 'fixes', title: 'T', passed: false, summary: '<img src=x onerror=alert(1)>' }] } });
    await mount('/exam/support-l1/result');
    expect(container.querySelector('img')).toBeNull();
    expect(text()).toContain('<img src=x');
  });
});

describe('R4 Role passed', () => {
  it('shows the pass with the record link', async () => {
    currentAttempt = published({ result: { result: 'passed', items_passed: 5, pass_items: 4, published_at: '2027-02-14T10:00:00Z', retry_after: null, items: items.map((i) => ({ ...i, passed: true })) } });
    await mount('/exam/support-l1/result');
    expect(container.querySelector('h1')?.textContent).toBe('You are ready for Support L1');
    expect(text()).toContain('Role passed');
    expect(text()).toContain('5 of 5 scored items');
    expect(container.querySelector('a[href="/record"]')?.textContent).toBe('See your track record');
    expect(text()).not.toContain('retry');
  });
});

describe('result routing', () => {
  it('polls only while the result is still coming', () => {
    const at = (state: string, defend?: { closes_at: string; closed: boolean }) =>
      ({ state, defend: defend && { questions: [], answers: [], ...defend } }) as unknown as ExamAttempt;
    expect(examPollInterval(at('grade_pending'))).toBe(10000);
    expect(examPollInterval(at('submitted', { closes_at: '2027-01-01T00:00:00Z', closed: true }))).toBe(10000);
    expect(examPollInterval(at('submitted', { closes_at: '2999-01-01T00:00:00Z', closed: false }))).toBe(false);
    expect(examPollInterval(at('submitted', { closes_at: '2001-01-01T00:00:00Z', closed: false }))).toBe(10000);
    for (const state of ['published', 'appealed', 'running', 'voided', 'lost']) expect(examPollInterval(at(state))).toBe(false);
    expect(examPollInterval(null)).toBe(false);
  });

  it('sends a published attempt from the day to the result', async () => {
    currentAttempt = published();
    await mount('/exam/support-l1/day', () => router.state.location.pathname === '/exam/support-l1/result');
    expect(container.querySelector('h1')?.textContent).toBe('Not yet.');
  });

  it('keeps Start on the rules when a published attempt can start again', async () => {
    currentAttempt = published();
    rulesBody = rules({ can_start: true, reasons: [] });
    await mount('/exam/support-l1');
    expect(router.state.location.pathname).toBe('/exam/support-l1');
    expect([...container.querySelectorAll('button')].some((b) => b.textContent?.startsWith('Start the exam'))).toBe(true);
  });

  it('offers the result link when the learner cannot start yet', async () => {
    currentAttempt = published();
    await mount('/exam/support-l1');
    expect(container.querySelector('a[href="/exam/support-l1/result"]')?.textContent).toBe('See your last result');
  });

  it('Not now only navigates for a published attempt, no DELETE', async () => {
    currentAttempt = published();
    rulesBody = rules({ can_start: true, reasons: [] });
    await mount('/exam/support-l1');
    const notNow = [...container.querySelectorAll('button')].find((b) => b.textContent === 'Not now') as HTMLButtonElement;
    await act(async () => notNow.click());
    await until(() => router.state.location.pathname === '/path');
    expect(calls.filter((c) => c.method === 'DELETE')).toEqual([]);
  });
});

const withWindow = (over: Partial<ExamAttempt> = {}) => published({ result: { ...published().result!, appeal_until: '2999-02-21T10:00:00Z' }, ...over });
const area = () => container.querySelector('textarea#appeal-reason') as HTMLTextAreaElement;
const sendButton = () => [...container.querySelectorAll('button')].find((b) => b.textContent === 'Send appeal') as HTMLButtonElement | undefined;
async function type(value: string) {
  const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')!.set!;
  await act(async () => {
    setter.call(area(), value);
    area().dispatchEvent(new Event('input', { bubbles: true }));
  });
}
const appeals = () => calls.filter((c) => c.method === 'POST' && c.url.endsWith('/appeal'));

describe('L6 appeal', () => {
  it('offers the form with the deadline while appeal_until is set', async () => {
    currentAttempt = withWindow();
    await mount('/exam/support-l1/result');
    expect(text()).toContain('You can appeal once, until 21 February 2999');
    expect(text()).toContain('A person reads your answers and the grade.');
    expect(area()).not.toBeNull();
    expect(sendButton()).toBeDefined();
  });

  it('refuses an empty or too long reason without calling the API', async () => {
    currentAttempt = withWindow();
    await mount('/exam/support-l1/result');
    await act(async () => sendButton()!.click());
    expect(container.querySelector('[role="alert"]')?.textContent).toBe('Write a reason before you send.');
    await type('   ');
    await act(async () => sendButton()!.click());
    expect(container.querySelector('[role="alert"]')?.textContent).toBe('Write a reason before you send.');
    await type('x'.repeat(1001));
    await act(async () => sendButton()!.click());
    expect(container.querySelector('[role="alert"]')?.textContent).toBe('Keep your reason to 1,000 characters.');
    await type('bad\u0007reason');
    await act(async () => sendButton()!.click());
    expect(container.querySelector('[role="alert"]')?.textContent).toContain('special characters');
    await type('bad\u0085reason');
    await act(async () => sendButton()!.click());
    expect(container.querySelector('[role="alert"]')?.textContent).toContain('special characters');
    expect(appeals()).toEqual([]);
  });

  it('sends the trimmed reason and shows the open appeal from the answer', async () => {
    currentAttempt = withWindow();
    appealReply = { status: 201, body: { attempt: published({ state: 'appealed', appeal: { state: 'open', reason: 'The reboot test was wrong.', created_at: '2027-02-15T09:00:00Z', resolved_at: null } }) } };
    await mount('/exam/support-l1/result');
    await type('  The reboot test was wrong.  ');
    await act(async () => sendButton()!.click());
    await until(() => text().includes('A person will review it.'));
    expect(appeals()).toEqual([{ url: '/v1/exams/attempts/a1/appeal', method: 'POST', body: '{"reason":"The reboot test was wrong."}' }]);
    expect(area()).toBeNull();
  });

  it('says so when the window closed under the learner and reloads', async () => {
    currentAttempt = withWindow();
    appealReply = { status: 409, body: { error: 'appeal_closed' } };
    await mount('/exam/support-l1/result');
    await type('Wrong item.');
    await act(async () => sendButton()!.click());
    await until(() => container.querySelector('[role="alert"]')?.textContent === 'The time to appeal is over. Reloading.');
  });

  it('shows an upheld appeal with the note', async () => {
    currentAttempt = published({ appeal: { state: 'upheld', reason: 'r', created_at: '2027-02-15T09:00:00Z', resolved_at: '2027-02-16T09:00:00Z', note: 'The reboot did clear the space.' } });
    await mount('/exam/support-l1/result');
    expect(text()).toContain('We reviewed your appeal. The result stands.');
    expect(text()).toContain('The reboot did clear the space.');
    expect(area()).toBeNull();
  });

  it('shows the closed window with no form once appeal_until is gone', async () => {
    currentAttempt = published();
    await mount('/exam/support-l1/result');
    expect(text()).toContain('The time to appeal is over.');
    expect(area()).toBeNull();
  });

  it('shows the overturned R4 pass with the line and the note', async () => {
    currentAttempt = published({
      result: { result: 'passed', items_passed: 4, pass_items: 4, published_at: '2027-02-14T10:00:00Z', retry_after: null, items: items.map((i) => ({ ...i, passed: true })) },
      appeal: { state: 'overturned', reason: 'r', created_at: '2027-02-15T09:00:00Z', resolved_at: '2027-02-16T09:00:00Z', note: 'Your reboot check was right.' },
    });
    await mount('/exam/support-l1/result');
    expect(container.querySelector('h1')?.textContent).toBe('You are ready for Support L1');
    expect(text()).toContain('Changed after your appeal.');
    expect(text()).toContain('Your reboot check was right.');
  });
});

describe('L6 defend while preparing', () => {
  it('says Preparing your questions. and shows no answer boxes', async () => {
    currentAttempt = { id: 'a1', role: 'support-l1', role_title: 'Support L1', state: 'submitted', test_out: false, time_factor: 1, submitted_at: '2027-02-14T10:00:00Z', defend: { preparing: true } } as ExamAttempt;
    await mount('/exam/support-l1/result');
    expect(text()).toContain('Preparing your questions.');
    expect(container.querySelector('textarea')).toBeNull();
    expect(examPollInterval(currentAttempt)).toBe(10000);
  });
});
