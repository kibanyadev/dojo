import { useEffect, useState, type ReactNode } from 'react';
import { useParams } from 'react-router';
import { Logo } from '../components/Logo';
import { EntryCard } from '../components/RecordEntry';
import { fetchPublicRecord, type PublicResult } from '../lib/record';

function Shell({ children }: { children: ReactNode }) {
  return (
    <div className="min-h-screen bg-bg font-sans text-fg">
      <header className="border-b border-line">
        <div className="mx-auto flex max-w-[1200px] items-center gap-2.5 px-4 py-3 md:px-6">
          <Logo size={28} stroke={2.66} />
          <span className="font-mono text-base font-semibold md:text-lg">Stack Dojo</span>
        </div>
      </header>
      <main className="mx-auto flex max-w-[760px] flex-col gap-4 px-4 pt-8 pb-12 md:px-6 md:pt-10">{children}</main>
    </div>
  );
}

/** The shared record at /r/:token: no sign-in, no app chrome, no analytics. */
export function PublicRecordPage() {
  const { token = '' } = useParams();
  const [result, setResult] = useState<PublicResult | null>(null);
  useEffect(() => {
    let live = true;
    void fetchPublicRecord(token).then((r) => live && setResult(r));
    return () => {
      live = false;
    };
  }, [token]);

  if (!result) return <Shell><p role="status" className="text-muted">Loading...</p></Shell>;
  if (!result.ok) {
    return (
      <Shell>
        <h1 className="m-0 text-[30px] font-extrabold tracking-tight">{result.reason === 'not_shared' ? 'This record is not shared.' : 'Could not load this record.'}</h1>
        {result.reason === 'failed' && <p className="text-fg2">Check your connection and reload the page.</p>}
      </Shell>
    );
  }
  const { name, entries } = result.record;
  return (
    <Shell>
      <h1 className="m-0 text-[30px] leading-[1.1] font-extrabold tracking-[-1px] md:text-[44px]">{name ?? 'A Stack Dojo track record'}</h1>
      {name && <p className="m-0 text-[13px] text-muted">Name given by the learner.</p>}
      <p className="m-0 text-sm leading-[1.55] text-fg2">Verified by Stack Dojo means the learner passed the role exam. Stack Dojo verifies the exam, not the name.</p>
      <ul aria-label="Track record" className="m-0 mt-2 flex list-none flex-col gap-4 p-0">
        {entries.map((e) => (
          <EntryCard key={`${e.kind}:${e.ref}`} entry={e} />
        ))}
      </ul>
    </Shell>
  );
}
