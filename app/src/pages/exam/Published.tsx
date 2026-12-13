import { useState, type FormEvent } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Link } from 'react-router';
import { appealAttempt, EXAM_CURRENT_KEY, EXAM_KEY, EXAM_MESSAGES, type ExamAttempt, type ExamResultItem } from '../../lib/exam';
import { hhmm } from '../../lib/examClock';
import { ME_KEY } from '../../lib/me';
import { Headline } from '../Today';

const card = 'flex flex-col gap-3 rounded-2xl border border-line bg-surface p-5';
const primaryBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border-0 bg-accent px-[18px] text-[15px] font-bold text-accentfg no-underline';
const ghostBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border border-line bg-surface px-[18px] text-[15px] font-bold text-fg no-underline';
const chip = 'inline-flex h-[26px] items-center whitespace-nowrap rounded-md bg-surface2 px-2.5 font-mono text-xs font-bold';

const day = (iso: string) => new Date(iso).toLocaleDateString('en-GB', { day: 'numeric', month: 'short', timeZone: 'UTC' });

function Items({ items, passed }: { items: ExamResultItem[]; passed: number }) {
  return (
    <section aria-labelledby="exam-items" className={card}>
      <div className="flex items-center justify-between">
        <h2 id="exam-items" className="m-0 text-base font-extrabold">
          Scored items
        </h2>
        <span className={chip}>
          {passed} of {items.length}
        </span>
      </div>
      <ul className="m-0 flex list-none flex-col gap-3 p-0">
        {items.map((it) => (
          <li key={it.code} className="flex items-center gap-3 rounded-xl border border-line px-3.5 py-3">
            <span aria-hidden="true" className={`size-2.5 flex-none rounded-full ${it.passed ? 'bg-ok' : 'bg-[#8A5A00]'}`} />
            <span className="flex-none font-mono text-xs text-muted">{it.code}</span>
            <span className="min-w-0 flex-1 text-sm font-medium">{it.title}</span>
            <span className="font-mono text-[11px] text-muted">{it.passed ? 'passed' : 'not yet'}</span>
          </li>
        ))}
      </ul>
    </section>
  );
}

const dayMonth = (iso: string) => new Date(iso).toLocaleDateString('en-GB', { day: 'numeric', month: 'long' });
const longDay = (iso: string) => new Date(iso).toLocaleDateString('en-GB', { day: 'numeric', month: 'long', year: 'numeric' });
const REASON_MAX = 1000;
const REASON_HINT = 'Say which part you think was marked wrong, and why.';

/** The server refuses control characters other than a line break (R85). */
const hasControl = (s: string) => [...s].some((c) => {
  const n = c.charCodeAt(0);
  return (n < 32 && n !== 10 && n !== 13) || (n >= 127 && n <= 159);
});

function reasonProblem(raw: string): string {
  const reason = raw.trim();
  if (reason === '') return 'Write a reason before you send.';
  if ([...reason].length > REASON_MAX) return 'Keep your reason to 1,000 characters.';
  if (hasControl(reason)) return 'Remove the special characters from your reason and try again.';
  return '';
}

function AppealForm({ attempt, until }: { attempt: ExamAttempt; until: string }) {
  const client = useQueryClient();
  const [reason, setReason] = useState('');
  const [problem, setProblem] = useState('');
  const [busy, setBusy] = useState(false);
  async function send(e: FormEvent) {
    e.preventDefault();
    if (busy) return;
    const bad = reasonProblem(reason);
    setProblem(bad);
    if (bad) return;
    setBusy(true);
    const result = await appealAttempt(attempt.id, reason.trim());
    setBusy(false);
    if (result.ok) {
      if (result.attempt) client.setQueryData(EXAM_CURRENT_KEY, result.attempt);
      return;
    }
    if (result.reason === 'signed_out') return client.setQueryData(ME_KEY, null);
    if (result.reason === 'appeal_closed' || result.reason === 'appeal_exists') void client.invalidateQueries({ queryKey: EXAM_KEY });
    setProblem(EXAM_MESSAGES[result.reason]);
  }
  return (
    <form onSubmit={(e) => void send(e)} noValidate className="flex flex-col gap-3">
      <p className="m-0 text-sm leading-[1.55] text-fg2">
        Think a part was marked wrong? You can appeal once, until {longDay(until)}, {hhmm(until)}. A person reads your answers and the grade.
      </p>
      <label htmlFor="appeal-reason" className="text-sm font-bold">
        Why do you think it was marked wrong?
      </label>
      <textarea
        id="appeal-reason"
        rows={4}
        value={reason}
        aria-describedby="appeal-hint appeal-problem"
        aria-invalid={problem !== ''}
        onChange={(e) => setReason(e.target.value)}
        className="min-h-24 w-full resize-y rounded-[10px] border border-line bg-bg p-3 text-sm leading-normal text-fg"
      />
      <span id="appeal-hint" className="font-mono text-xs text-muted">
        {REASON_HINT} {[...reason].length} of {REASON_MAX.toLocaleString('en-US')} characters.
      </span>
      <p id="appeal-problem" role="alert" className="m-0 text-sm font-semibold text-bad empty:hidden">
        {problem}
      </p>
      <div>
        <button type="submit" disabled={busy} className={`${primaryBtn} disabled:opacity-45`}>
          {busy ? 'Sending...' : 'Send appeal'}
        </button>
      </div>
    </form>
  );
}

function Note({ text }: { text?: string | null }) {
  if (!text) return null;
  return <p className="m-0 border-l-2 border-line pl-3 text-sm leading-[1.55] whitespace-pre-line text-fg2">{text}</p>;
}

/** L6 Appeal and Appeal decided (3.14): the form while the window is open, then what happened to it. */
function Appeal({ attempt }: { attempt: ExamAttempt }) {
  const appeal = attempt.appeal;
  const until = attempt.result?.appeal_until;
  let body;
  if (appeal?.state === 'open' || (!appeal && attempt.state === 'appealed')) {
    body = (
      <>
        <p className="m-0 text-sm leading-[1.55] text-fg2">{appeal ? `Appeal sent on ${dayMonth(appeal.created_at)}. ` : 'Appeal sent. '}A person will review it.</p>
        {appeal?.reason && <p className="m-0 border-l-2 border-line pl-3 text-sm leading-[1.55] whitespace-pre-line text-fg2">{appeal.reason}</p>}
      </>
    );
  } else if (appeal?.state === 'upheld') {
    body = (
      <>
        <p className="m-0 text-sm leading-[1.55] text-fg2">We reviewed your appeal. The result stands.</p>
        <Note text={appeal.note} />
      </>
    );
  } else if (until && !appeal) {
    body = <AppealForm attempt={attempt} until={until} />;
  } else {
    body = <p className="m-0 text-sm leading-[1.55] text-fg2">The time to appeal is over.</p>;
  }
  return (
    <section aria-labelledby="exam-appeal" className={card}>
      <h2 id="exam-appeal" className="m-0 text-base font-extrabold">
        Appeal
      </h2>
      {body}
    </section>
  );
}

function NotYet({ attempt }: { attempt: ExamAttempt }) {
  const r = attempt.result!;
  const items = r.items ?? [];
  const held = items.filter((i) => !i.passed);
  return (
    <>
      <div className="flex flex-col gap-2">
        <span className="font-mono text-[13px] text-muted">
          {attempt.role_title} exam · result{r.published_at ? ` · graded ${day(r.published_at)}` : ''}
        </span>
        <Headline text="Not yet." />
      </div>
      <div className="grid items-start gap-6 md:grid-cols-[1fr_380px]">
        <div className="flex min-w-0 flex-col gap-4">
          <Items items={items} passed={r.items_passed ?? 0} />
          <section aria-labelledby="exam-held" className={`${card} border-[#8A5A00]`}>
            <h2 id="exam-held" className="m-0 text-base font-extrabold">
              What didn&apos;t hold
            </h2>
            {held.map((i) => (
              <p key={i.code} className="m-0 text-sm leading-[1.55] text-fg2">
                <b>
                  {i.code} · {i.title}.
                </b>{' '}
                {i.summary}
              </p>
            ))}
            <p className="m-0 text-sm leading-[1.55] text-fg2">The defend step is feedback only and did not count. Your result is also in your email.</p>
          </section>
          <Appeal attempt={attempt} />
        </div>
        <section aria-labelledby="exam-retry" className={card}>
          <div className="flex items-center justify-between gap-3">
            <h2 id="exam-retry" className="m-0 text-base font-extrabold">
              Before you retry
            </h2>
            {r.retry_after && <span className={chip}>retry from {day(r.retry_after)}</span>}
          </div>
          <p className="m-0 text-sm leading-[1.45]">You need {r.pass_items ?? 0} of {items.length} items to pass. Practice what did not hold, then try again.</p>
          <div>
            <Link to="/practice" className={primaryBtn}>
              Practice
            </Link>
          </div>
        </section>
      </div>
    </>
  );
}

function Passed({ attempt }: { attempt: ExamAttempt }) {
  const r = attempt.result!;
  const ticks = ['You have done the work of a full day. Show it to an employer.', 'Your exam work is in your track record, verified.'];
  return (
    <>
      <div className="flex flex-col gap-2">
        <span className="font-mono text-[13px] text-muted">{attempt.role} · role exam passed</span>
        <Headline text={`You are ready for ${attempt.role_title}`} />
      </div>
      <section aria-labelledby="exam-passed" className={`${card} border-2 border-accent md:max-w-[760px]`}>
        <div className="text-xs font-bold tracking-[0.8px] text-muted uppercase">Role passed</div>
        <h2 id="exam-passed" className="m-0 text-[28px] font-extrabold tracking-[-0.8px]">
          Ready for {attempt.role_title}
        </h2>
        <p className="m-0 text-sm leading-[1.55] text-fg2">
          You worked a full {attempt.role_title} day on your own: {r.items_passed ?? 0} of {(r.items ?? []).length} scored items.
        </p>
        {r.items && r.items.length > 0 && <Items items={r.items} passed={r.items_passed ?? 0} />}
        <div className="text-xs font-bold tracking-[0.8px] text-muted uppercase">What this means</div>
        <ul className="m-0 flex list-none flex-col gap-3 p-0">
          {ticks.map((t) => (
            <li key={t} className="flex items-start gap-2.5 text-sm leading-[1.45]">
              <span aria-hidden="true" className="inline-flex size-5 flex-none items-center justify-center rounded-full bg-ok text-xs font-extrabold text-white">
                ✓
              </span>
              {t}
            </li>
          ))}
        </ul>
        {attempt.appeal?.state === 'overturned' && (
          <div className="flex flex-col gap-2">
            <p className="m-0 text-sm font-bold">Changed after your appeal.</p>
            <Note text={attempt.appeal.note} />
          </div>
        )}
        <div className="flex flex-wrap gap-3">
          <Link to="/record" className={primaryBtn}>
            See your track record
          </Link>
          <Link to="/path" className={ghostBtn}>
            Back to your path
          </Link>
        </div>
      </section>
    </>
  );
}

/** L6 Not yet and R4 Role passed (technical-design 3.13): the published or appealed attempt. */
export function Published({ attempt }: { attempt: ExamAttempt }) {
  const result = attempt.result?.result;
  if (result === 'passed') return <Passed attempt={attempt} />;
  if (result === 'not_yet') return <NotYet attempt={attempt} />;
  return (
    <div className="flex flex-col items-start gap-4">
      <Headline text="Your result is in." />
      <p className="m-0 text-sm text-fg2">It is also in your email.</p>
      <Link to="/today" className={ghostBtn}>
        Back to Today
      </Link>
    </div>
  );
}
