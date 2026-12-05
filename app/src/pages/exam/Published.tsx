import { Link } from 'react-router';
import type { ExamAttempt, ExamResultItem } from '../../lib/exam';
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

const APPEAL_RULE = 'Think we got an item wrong? You can ask for a second look once per attempt, within 7 days of the result.';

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
          <p className="m-0 text-[13px] leading-[1.55] text-muted">{attempt.state === 'appealed' ? 'Your appeal is with a person.' : APPEAL_RULE}</p>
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
        {attempt.state === 'appealed' && <p className="m-0 text-[13px] text-muted">Your appeal is with a person.</p>}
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
