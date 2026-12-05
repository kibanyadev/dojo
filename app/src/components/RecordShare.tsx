import { useId, useState, type FormEvent } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Toggle } from './Toggle';
import { NAME_MESSAGES, RECORD_KEY, nameProblem, putName, putShare, type RecordView } from '../lib/record';

const CARD = 'flex flex-col gap-3 rounded-2xl border border-line bg-surface p-5';
const EYEBROW = 'm-0 text-xs font-bold tracking-[0.8px] text-muted uppercase';
const BTN = 'inline-flex h-11 items-center justify-center rounded-[10px] px-[18px] text-[15px] font-bold';
const GHOST = `${BTN} border border-line bg-surface text-fg`;

/** The share switch: turning on shows the link once; Regenerate replaces it; off clears it (R64). */
export function ShareCard({ record }: { record: RecordView }) {
  const queryClient = useQueryClient();
  const noteId = useId();
  const [url, setUrl] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [note, setNote] = useState('');

  const patch = (shared: boolean) => queryClient.setQueryData<RecordView>(RECORD_KEY, (cur) => (cur ? { ...cur, shared } : cur));

  async function send(body: { shared: boolean } | { regenerate: true }) {
    setBusy(true);
    setNote('');
    const res = await putShare(body);
    setBusy(false);
    if (!res.ok) return setNote('Could not change sharing. Please try again.');
    setUrl(res.url);
    patch(res.shared);
  }

  async function copy() {
    if (!url) return;
    try {
      await navigator.clipboard.writeText(url);
      setNote('Link copied.');
    } catch {
      setNote('Could not copy. Select the link and copy it.');
    }
  }

  return (
    <section aria-labelledby={`${noteId}-t`} className={CARD}>
      <h2 id={`${noteId}-t`} className={EYEBROW}>
        Share it
      </h2>
      <p className="m-0 text-sm leading-[1.55] text-fg2">One link for an internship or a job application. It shows only verified work and what you choose to show.</p>
      <Toggle title="Share my record" checked={record.shared} disabled={busy} onChange={(on) => void send({ shared: on })} describedBy={noteId} />
      {record.shared && url && (
        <>
          <input readOnly value={url} aria-label="Your share link" onFocus={(e) => e.currentTarget.select()} className="rounded-[10px] border border-line bg-surface2 px-3 py-2.5 font-mono text-[13px] text-fg" />
          <p className="m-0 text-xs leading-[1.55] text-muted">This link is shown once. Copy it now.</p>
        </>
      )}
      {record.shared && !url && <p className="m-0 text-xs leading-[1.55] text-muted">Your link was shown when you turned sharing on. Regenerate it to get a new one; the old one stops working.</p>}
      {record.shared && (
        <div className="flex flex-wrap items-center gap-3">
          {url && (
            <button type="button" onClick={() => void copy()} className={`${BTN} border-0 bg-accent text-accentfg`}>
              Copy link
            </button>
          )}
          <button type="button" disabled={busy} onClick={() => void send({ regenerate: true })} className={GHOST}>
            Regenerate link
          </button>
        </div>
      )}
      <p id={noteId} role="status" aria-live="polite" className="m-0 text-xs leading-[1.55] text-muted empty:hidden">
        {note}
      </p>
      {!record.shared && <p className="m-0 text-xs leading-[1.55] text-muted">Off by default. You choose what is public.</p>}
    </section>
  );
}

/** R69: a name typed by the learner, never prefilled; blank clears it. */
export function NameCard({ record }: { record: RecordView }) {
  const queryClient = useQueryClient();
  const id = useId();
  const [draft, setDraft] = useState(record.name ?? '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [saved, setSaved] = useState(false);

  const problem = nameProblem(draft);
  const unchanged = draft.trim() === (record.name ?? '');

  async function onSubmit(e: FormEvent) {
    e.preventDefault();
    if (problem || unchanged || busy) return;
    setBusy(true);
    setError('');
    const res = await putName(draft);
    setBusy(false);
    if (!res.ok) return setError(NAME_MESSAGES[res.reason]);
    setDraft(res.name ?? '');
    setSaved(true);
    queryClient.setQueryData<RecordView>(RECORD_KEY, (cur) => (cur ? { ...cur, name: res.name } : cur));
  }

  const shown = error || (problem ? NAME_MESSAGES[problem] : saved ? 'Saved.' : '');
  return (
    <form onSubmit={onSubmit} noValidate className={CARD}>
      <label htmlFor={id} className="text-base font-extrabold">
        Name on your shared record
      </label>
      <input
        id={id}
        name="record_name"
        type="text"
        value={draft}
        onChange={(e) => {
          setDraft(e.target.value);
          setSaved(false);
          setError('');
        }}
        aria-describedby={`${id}-n`}
        aria-invalid={shown && !saved ? true : undefined}
        autoComplete="off"
        className="h-11 rounded-[10px] border border-ctl bg-surface px-3 text-sm text-fg"
      />
      <p id={`${id}-n`} className="m-0 text-[13px] leading-[1.55] text-muted">
        Shown only on your share link. Leave it empty to stay anonymous.
      </p>
      <div className="flex flex-wrap items-center justify-between gap-2.5">
        <p role="status" aria-live="polite" className={`m-0 font-mono text-xs ${saved ? 'text-ok' : 'text-bad'}`}>
          {shown}
        </p>
        <button type="submit" disabled={!!problem || unchanged || busy} aria-busy={busy} className="inline-flex h-11 items-center justify-center rounded-[10px] border-0 bg-accent px-3.5 text-sm font-bold text-accentfg disabled:opacity-45 md:h-9">
          {busy ? 'Saving...' : 'Save'}
        </button>
      </div>
    </form>
  );
}
