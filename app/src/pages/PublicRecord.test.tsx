// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createMemoryRouter, RouterProvider } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { publicRecordRoutes } from '../routes';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let container: HTMLDivElement;
let root: Root;
let fetchMock: ReturnType<typeof vi.fn>;

async function mount(answer: () => Response | Promise<Response>) {
  fetchMock = vi.fn(async () => answer());
  vi.stubGlobal('fetch', fetchMock);
  const router = createMemoryRouter(publicRecordRoutes, { initialEntries: ['/r/tok-en_1'] });
  await act(async () => root.render(<RouterProvider router={router} />));
  for (let i = 0; i < 3; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
}

const entries = [
  { kind: 'role', ref: 'support-l1', title: 'Support L1', passed_at: '2026-11-14T10:00:00Z', label: 'verified' },
  { kind: 'item', ref: 'support-l1/disk-01', title: 'Disk full', passed_at: '2026-11-01T10:00:00Z', label: 'practice' },
];

beforeEach(() => {
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

describe('public record', () => {
  it('shows the learner name as the heading with its note', async () => {
    await mount(() => Response.json({ name: 'Irene Martín', entries }));
    expect(container.querySelector('h1')?.textContent).toBe('Irene Martín');
    expect(container.textContent).toContain('Name given by the learner.');
    expect(container.textContent).toContain('Verified by Stack Dojo');
    expect(container.textContent).toContain('Practice');
    expect(container.querySelector('header nav, [href="/app/signin"]')).toBeNull();
  });

  it('falls back to the anonymous heading when there is no name', async () => {
    await mount(() => Response.json({ entries }));
    expect(container.querySelector('h1')?.textContent).toBe('A Stack Dojo track record');
    expect(container.textContent).not.toContain('Name given by the learner.');
  });

  it('renders a hostile name as text, never as markup', async () => {
    await mount(() => Response.json({ name: '<img src=x onerror=alert(1)>', entries: [] }));
    expect(container.querySelector('img')).toBeNull();
    expect(container.querySelector('h1')?.textContent).toBe('<img src=x onerror=alert(1)>');
  });

  it('reads without a session or a referrer', async () => {
    await mount(() => Response.json({ entries: [] }));
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock).toHaveBeenCalledWith('/v1/records/tok-en_1', { credentials: 'omit', referrerPolicy: 'no-referrer' });
  });

  it('says the record is not shared for an unknown, revoked or unshared token', async () => {
    await mount(() => Response.json({ error: 'not_found' }, { status: 404 }));
    expect(container.querySelector('h1')?.textContent).toBe('This record is not shared.');
  });

  it('words a failed load differently from a missing record', async () => {
    await mount(() => new Response(null, { status: 500 }));
    expect(container.querySelector('h1')?.textContent).toBe('Could not load this record.');
  });
});
