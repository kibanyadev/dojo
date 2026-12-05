import { useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Navigate } from 'react-router';
import { AppFrame } from '../components/AppFrame';
import { EntryCard } from '../components/RecordEntry';
import { NameCard, ShareCard } from '../components/RecordShare';
import { Toggle } from '../components/Toggle';
import type { Me } from '../lib/me';
import { READ_MESSAGES, ReadError } from '../lib/read';
import { RECORD_KEY, putItemShown, useRecord, type RecordEntry, type RecordView } from '../lib/record';

function ItemToggle({ entry }: { entry: RecordEntry }) {
  const queryClient = useQueryClient();
  const [failed, setFailed] = useState(false);
  async function onChange(shown: boolean) {
    setFailed(false);
    if (!(await putItemShown(entry.ref, shown))) return setFailed(true);
    queryClient.setQueryData<RecordView>(RECORD_KEY, (cur) => cur && { ...cur, entries: cur.entries.map((e) => (e.ref === entry.ref && e.kind === 'item' ? { ...e, shown } : e)) });
  }
  return (
    <>
      <Toggle title="Show on my shared record" checked={entry.shown === true} onChange={(on) => void onChange(on)} />
      {failed && (
        <p role="alert" className="m-0 text-[13px] font-semibold text-bad">
          Could not save. Please try again.
        </p>
      )}
    </>
  );
}

function Body({ me }: { me: Me }) {
  const record = useRecord();
  if (record.isPending) return <p role="status" className="text-muted">Loading your track record...</p>;
  if (record.isError) {
    const err = record.error;
    if (err instanceof ReadError && err.reason === 'signed_out') return <Navigate to="/signin" replace />;
    return (
      <div role="alert">
        <p className="text-bad">{READ_MESSAGES[err instanceof ReadError ? err.reason : 'failed']}</p>
        <button type="button" onClick={() => void record.refetch()} className="h-11 rounded-[10px] border border-line bg-surface px-3.5 text-sm font-bold md:h-9">
          Retry
        </button>
      </div>
    );
  }
  const data = record.data;
  return (
    <>
      <div className="font-mono text-[13px] text-muted">@{me.username} · track record</div>
      <h1 className="m-0 mt-3 text-[30px] leading-[1.06] font-extrabold tracking-[-1.5px] md:text-[44px]">
        Work an employer <span className="bg-(image:--hlbg) bg-clip-text text-transparent">can open</span>
      </h1>
      <p className="mt-4 mb-6 max-w-[60ch] text-[15px] leading-[1.55] text-fg2">Every passed role and every practice item you choose to show, with the real work behind it.</p>
      <div className="grid items-start gap-[18px] lg:grid-cols-[1fr_380px] lg:gap-6">
        <div className="flex flex-col gap-4 lg:order-last">
          <ShareCard record={data} />
          <NameCard key={data.name ?? ''} record={data} />
        </div>
        {data.entries.length === 0 ? (
          <p className="m-0 rounded-2xl border border-line bg-surface p-5 text-sm leading-[1.55] text-fg2">Your record fills in as you pass tickets and roles.</p>
        ) : (
          <ul aria-label="Your track record" className="m-0 flex list-none flex-col gap-4 p-0">
            {data.entries.map((e) => (
              <EntryCard key={`${e.kind}:${e.ref}`} entry={e}>
                {e.kind === 'item' && <ItemToggle entry={e} />}
              </EntryCard>
            ))}
          </ul>
        )}
      </div>
    </>
  );
}

/** R5: the learner's track record with its share, item and name controls. */
export function RecordPage({ me }: { me: Me }) {
  return (
    <AppFrame me={me}>
      <Body me={me} />
    </AppFrame>
  );
}
