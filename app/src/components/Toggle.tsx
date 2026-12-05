import type { ReactNode } from 'react';

/** A labelled switch row (the track is decorative; the checkbox carries the role). */
export function Toggle({ title, hint, checked, disabled, onChange, describedBy }: { title: ReactNode; hint?: ReactNode; checked: boolean; disabled?: boolean; onChange: (next: boolean) => void; describedBy?: string }) {
  return (
    <label className="flex min-h-11 cursor-pointer items-center justify-between gap-4 border-t border-line py-3.5">
      <span className="flex flex-col gap-0.5">
        <span className="text-sm font-bold">{title}</span>
        {hint && <span className="text-[13px] text-muted">{hint}</span>}
      </span>
      <input type="checkbox" role="switch" checked={checked} disabled={disabled} aria-describedby={describedBy} onChange={(e) => onChange(e.target.checked)} className="peer sr-only" />
      <span
        aria-hidden="true"
        className="relative h-6 w-10 flex-none rounded-full bg-line transition-colors peer-checked:bg-accent peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-accentink peer-disabled:opacity-45 peer-checked:[&>span]:translate-x-4"
      >
        <span className="absolute top-[3px] left-[3px] h-[18px] w-[18px] rounded-full bg-white transition-transform" />
      </span>
    </label>
  );
}
