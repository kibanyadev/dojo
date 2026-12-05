import type { ReactNode } from 'react';
import type { RecordEntry } from '../lib/record';

export const RECORD_LABEL = { verified: 'Verified by Stack Dojo', practice: 'Practice' } as const;

/** One entry of the track record, as on R5 and on the public page. */
export function EntryCard({ entry, children }: { entry: RecordEntry; children?: ReactNode }) {
  const verified = entry.label === 'verified';
  return (
    <li className="flex flex-col gap-3 rounded-2xl border border-line bg-surface p-5">
      <div className="flex flex-wrap items-center gap-3">
        <h3 className="m-0 text-[17px] font-extrabold">{entry.title}</h3>
        <span className={`inline-flex h-[26px] flex-none items-center rounded-md px-2.5 text-xs font-bold whitespace-nowrap ${verified ? 'bg-oksoft text-ok' : 'bg-surface2 text-fg2'}`}>{RECORD_LABEL[entry.label]}</span>
      </div>
      <div className="font-mono text-xs text-muted">
        {entry.kind === 'role' ? 'role' : 'practice'} · passed {entry.passed_at.slice(0, 10)}
      </div>
      {children}
    </li>
  );
}
