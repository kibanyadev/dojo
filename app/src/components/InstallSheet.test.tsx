// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { captureInstallPrompt, INSTALL_DISMISSED_KEY, resetInstallState } from '../lib/install';
import { InstallSheet } from './InstallSheet';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const IPHONE = 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1';
const ANDROID = 'Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Mobile Safari/537.36';

let container: HTMLDivElement;
let root: Root;
let win: Window;
let firstState: string | null;
let onboardingReads: number;
let prompt: ReturnType<typeof vi.fn>;

function setup({ phone = true, standalone = false, ua = ANDROID }: { phone?: boolean; standalone?: boolean; ua?: string } = {}) {
  vi.stubGlobal(
    'matchMedia',
    vi.fn((q: string) => ({ matches: q.includes('max-width') ? phone : q.includes('standalone') ? standalone : false })),
  );
  Object.defineProperty(navigator, 'userAgent', { value: ua, configurable: true });
}

async function settle() {
  for (let i = 0; i < 4; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
}

async function mount() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  await act(async () => root.render(<QueryClientProvider client={client}><InstallSheet /></QueryClientProvider>));
  await settle();
}

async function chromePrompt() {
  await act(async () => {
    win.dispatchEvent(Object.assign(new Event('beforeinstallprompt', { cancelable: true }), { prompt, userChoice: Promise.resolve({ outcome: 'accepted' as const }) }));
  });
}

const dialog = () => container.querySelector('[role="dialog"]');
const button = (name: string) => [...container.querySelectorAll('button')].find((b) => b.textContent === name);

beforeEach(() => {
  localStorage.clear();
  resetInstallState();
  win = new EventTarget() as unknown as Window;
  captureInstallPrompt(win);
  firstState = 'passed';
  onboardingReads = 0;
  prompt = vi.fn(async () => {});
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      if (path === '/v1/onboarding') {
        onboardingReads++;
        return Response.json({ next_step: 'done', path: { slug: 'systems-devops', chosen: true }, cli_connected: true, first_ticket: { id: 'support-l1/perms-03', title: 'x', state: firstState } });
      }
      return new Response('', { status: 404 });
    }),
  );
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});

afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

describe('InstallSheet', () => {
  it('shows the board copy on a phone after a first pass, with Chrome ready to prompt', async () => {
    setup();
    await chromePrompt();
    await mount();
    expect(dialog()?.getAttribute('aria-modal')).toBe('true');
    expect(dialog()?.textContent).toContain('Put Stack Dojo on your home screen');
    expect(dialog()?.textContent).toContain('one tap to your ticket');
    expect(dialog()?.textContent).toContain('Get a ping on your phone when dojo check finishes on your laptop, when a colleague sends a ticket and when an exam opens.');
    expect(button('Install Stack Dojo')).toBeTruthy();
    expect(button('Not now')).toBeTruthy();
    expect(dialog()?.textContent).toContain('On iPhone: tap Share');
    expect(dialog()?.textContent).toContain('Add to Home Screen');
  });

  it('on an iPhone shows the Share line and no Install button', async () => {
    setup({ ua: IPHONE });
    await mount();
    expect(dialog()).not.toBeNull();
    expect(button('Install Stack Dojo')).toBeUndefined();
    expect(dialog()?.textContent).toContain('Add to Home Screen');
  });

  it('stays hidden before a first pass', async () => {
    setup();
    firstState = 'started';
    await chromePrompt();
    await mount();
    expect(dialog()).toBeNull();
  });

  it('stays hidden on a wide screen and in the installed app, and never reads onboarding for them', async () => {
    setup({ phone: false });
    await chromePrompt();
    await mount();
    expect(dialog()).toBeNull();
    act(() => root.unmount());
    root = createRoot(container);
    setup({ standalone: true });
    await mount();
    expect(dialog()).toBeNull();
    expect(onboardingReads).toBe(0);
  });

  it('stays hidden where there is nothing to install with (no prompt, not iPhone)', async () => {
    setup();
    await mount();
    expect(dialog()).toBeNull();
  });

  it('Not now hides it and remembers for 30 days; a later visit within that time stays quiet', async () => {
    setup();
    await chromePrompt();
    await mount();
    await act(async () => button('Not now')!.click());
    expect(dialog()).toBeNull();
    expect(Number(localStorage.getItem(INSTALL_DISMISSED_KEY))).toBeGreaterThan(0);
    act(() => root.unmount());
    root = createRoot(container);
    await mount();
    expect(dialog()).toBeNull();
    // Thirty days and a minute later it is back.
    localStorage.setItem(INSTALL_DISMISSED_KEY, String(Date.now() - 30 * 24 * 60 * 60 * 1000 - 60_000));
    act(() => root.unmount());
    root = createRoot(container);
    await mount();
    expect(dialog()).not.toBeNull();
  });

  it('Install Stack Dojo runs Chrome\'s prompt', async () => {
    setup();
    await chromePrompt();
    await mount();
    await act(async () => button('Install Stack Dojo')!.click());
    await settle();
    expect(prompt).toHaveBeenCalledOnce();
  });

  it('Escape is Not now, Tab stays inside the sheet, and focus goes back to the opener', async () => {
    setup();
    await chromePrompt();
    const opener = document.createElement('button');
    document.body.append(opener);
    opener.focus();
    await mount();
    expect(dialog()!.contains(document.activeElement)).toBe(true);
    const last = button('Not now')!;
    last.focus();
    const tab = new KeyboardEvent('keydown', { key: 'Tab', bubbles: true, cancelable: true });
    await act(async () => void document.dispatchEvent(tab));
    expect(tab.defaultPrevented).toBe(true);
    expect(document.activeElement).toBe(button('Install Stack Dojo'));
    await act(async () => void document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })));
    expect(dialog()).toBeNull();
    expect(document.activeElement).toBe(opener);
    opener.remove();
  });
});
