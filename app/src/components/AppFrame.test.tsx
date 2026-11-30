// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { SUBSCRIPTIONS_KEY } from '../lib/notifications';
import { resubscribeIfStale } from '../lib/push';
import { AppFrame } from './AppFrame';

vi.mock('../lib/push', async (orig) => ({ ...(await orig<typeof import('../lib/push')>()), resubscribeIfStale: vi.fn() }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const me = { id: '1', username: 'irene', github_login: 'irene', email: null, language: 'en', usage_stats: true, analytics_consent: null };

let container: HTMLDivElement;
let root: Root;

class QuietES {
  addEventListener() {}
  close() {}
}

async function mount(client: QueryClient) {
  await act(async () => {
    root.render(
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <AppFrame me={me}>
            <p>page</p>
          </AppFrame>
        </MemoryRouter>
      </QueryClientProvider>,
    );
  });
  for (let i = 0; i < 3; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
}

beforeEach(() => {
  vi.stubGlobal('EventSource', QuietES);
  vi.stubGlobal('fetch', vi.fn(async () => new Response('', { status: 404 })));
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

describe('AppFrame push list refresh', () => {
  it('refreshes the push subscriptions list when the browser subscribed again', async () => {
    vi.mocked(resubscribeIfStale).mockResolvedValue(true);
    const client = new QueryClient();
    const invalidate = vi.spyOn(client, 'invalidateQueries');
    await mount(client);
    expect(invalidate.mock.calls.map((c) => c[0]?.queryKey)).toEqual([SUBSCRIPTIONS_KEY]);
  });

  it('leaves the list alone when nothing changed', async () => {
    vi.mocked(resubscribeIfStale).mockResolvedValue(false);
    const client = new QueryClient();
    const invalidate = vi.spyOn(client, 'invalidateQueries');
    await mount(client);
    expect(invalidate).not.toHaveBeenCalled();
  });
});
