import { useEffect, useId, useRef, type ReactNode } from 'react';

const FOCUSABLE = 'button:not([disabled]), a[href], textarea:not([disabled])';

/**
 * The exam's dialog (Leave, Pause, Submit): a card over a dim layer. The header stays above the layer (z-60), so Leave and Resume remain
 * reachable. `modal` traps Tab and closes on Escape; the pause dialog is not modal because the header must stay usable.
 */
export function ExamDialog({ title, modal = true, onClose, children }: { title: string; modal?: boolean; onClose?: () => void; children: ReactNode }) {
  const id = useId();
  const box = useRef<HTMLDivElement>(null);
  const close = useRef(onClose);
  useEffect(() => {
    close.current = onClose;
  });
  useEffect(() => {
    const previous = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    (box.current?.querySelector<HTMLElement>('[data-autofocus]') ?? box.current?.querySelector<HTMLElement>(FOCUSABLE))?.focus();
    function onKey(e: KeyboardEvent) {
      if (!modal) return;
      if (e.key === 'Escape') return close.current?.();
      if (e.key !== 'Tab') return;
      const nodes = [...(box.current?.querySelectorAll<HTMLElement>(FOCUSABLE) ?? [])];
      const first = nodes[0];
      const last = nodes.at(-1);
      if (!first || !last) return;
      if (!box.current?.contains(document.activeElement)) {
        e.preventDefault();
        first.focus();
      } else if (e.shiftKey && document.activeElement === first) {
        e.preventDefault();
        last.focus();
      } else if (!e.shiftKey && document.activeElement === last) {
        e.preventDefault();
        first.focus();
      }
    }
    document.addEventListener('keydown', onKey);
    return () => {
      document.removeEventListener('keydown', onKey);
      previous?.focus();
    };
  }, [modal]);
  return (
    <div className="fixed inset-0 z-50 flex items-end justify-center bg-black/50 md:items-center md:px-4 md:py-6">
      <div ref={box} role="dialog" aria-modal={modal} aria-labelledby={id} className="flex max-h-full w-full max-w-[560px] flex-col gap-3.5 overflow-y-auto rounded-t-[18px] border border-line bg-surface p-5 shadow-2xl md:rounded-[18px] md:p-7">
        <h2 id={id} className="m-0 text-[26px] leading-[1.15] font-extrabold tracking-[-0.6px]">
          {title}
        </h2>
        {children}
      </div>
    </div>
  );
}
