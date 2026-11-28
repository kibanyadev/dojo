import { useSyncExternalStore } from 'react';

/** Below the md breakpoint. */
const PHONE = '(max-width: 767.98px)';
const hasMedia = () => typeof window !== 'undefined' && typeof window.matchMedia === 'function';

function subscribePhone(on: () => void): () => void {
  if (!hasMedia()) return () => {};
  const query = window.matchMedia(PHONE);
  query.addEventListener('change', on);
  return () => query.removeEventListener('change', on);
}

const isPhone = () => (hasMedia() ? window.matchMedia(PHONE).matches : true);

/** True on a phone-width screen; true too where matchMedia is missing. */
export function useMobile(): boolean {
  return useSyncExternalStore(subscribePhone, isPhone, isPhone);
}
