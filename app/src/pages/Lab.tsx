import { useEffect, useRef, useState, type ReactNode, type Ref } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Link } from 'react-router';
import { AppFrame } from '../components/AppFrame';
import { HostedMachine } from '../components/HostedMachine';
import { Mentor } from '../components/Mentor';
import { ReportDialog } from '../components/ReportDialog';
import {
  announcement,
  endedOutcome,
  failedOutcome,
  fetchLab,
  hoursUsedText,
  labProgress,
  LAB_KEY,
  LAB_MESSAGES,
  startLab,
  stopLab,
  STEP_CLI_DONE,
  STEP_LABELS,
  STEP_STATE_WORDS,
  type HostedLab,
  type LabResult,
  type LabStep,
} from '../lib/lab';
import { ME_KEY, type Me } from '../lib/me';
import { READ_MESSAGES, ReadError } from '../lib/read';
import { Headline } from './Today';

const card = 'flex flex-col gap-4 rounded-2xl border border-line bg-surface p-5';
const primaryBtn =
  'inline-flex h-11 items-center justify-center rounded-[10px] border-0 bg-accent px-4 text-[15px] font-bold text-accentfg no-underline disabled:opacity-45 md:h-10';
const ghostBtn =
  'inline-flex h-11 items-center justify-center rounded-[10px] border border-ctl bg-surface px-4 text-[15px] font-bold text-fg no-underline disabled:opacity-45 md:h-10';

const WHY = [
  'Exams run on our machine, so everyone gets the same broken server',
  "Your laptop can't run labs? This is your lab too, for a few hours a week",
  'Isolated: no internet from inside, deleted when you finish',
];

function Tick({ size = 20 }: { size?: number }) {
  return (
    <span
      className="inline-flex flex-none items-center justify-center rounded-full bg-ok text-xs font-extrabold text-white"
      style={{ width: size, height: size }}
    >
      <span aria-hidden="true">✓</span>
      <span className="sr-only">Done</span>
    </span>
  );
}

// Every state is a shape and a word as well as a color: ✓ done, filled dot active, ring waiting, ✕ failed, dash skipped.
function StepMark({ state }: { state: LabStep['state'] }) {
  const base = 'inline-flex size-[22px] flex-none items-center justify-center rounded-full text-xs font-extrabold';
  const word = <span className="sr-only">{STEP_STATE_WORDS[state]}</span>;
  if (state === 'done') return <Tick size={22} />;
  if (state === 'active')
    return (
      <span className={`${base} bg-accent text-accentfg`}>
        <span aria-hidden="true" className="size-2 animate-pulse rounded-full bg-white motion-reduce:animate-none" />
        {word}
      </span>
    );
  if (state === 'failed')
    return (
      <span className={`${base} bg-bad text-white`}>
        <span aria-hidden="true">✕</span>
        {word}
      </span>
    );
  if (state === 'skipped')
    return (
      <span className={`${base} border-2 border-line text-muted`}>
        <span aria-hidden="true">–</span>
        {word}
      </span>
    );
  return (
    <span className={`${base} box-border border-2 border-muted`}>
      {word}
    </span>
  );
}

export function Steps({ lab, note }: { lab: Pick<HostedLab, 'state' | 'steps'> & { from_pool?: boolean }; note?: ReactNode }) {
  const pct = labProgress(lab);
  const counted = lab.steps.filter((s) => s.state !== 'skipped');
  const done = counted.filter((s) => s.state === 'done').length;
  return (
    <section aria-labelledby="lab-steps-title" className={card}>
      <div className="flex items-center gap-3">
        <h2 id="lab-steps-title" className="m-0 flex-1 text-[17px] font-extrabold">
          Preparing your machine
        </h2>
        <span className="font-mono text-[13px] text-muted">
          {done} of {counted.length} steps
        </span>
      </div>
      <div
        role="progressbar"
        aria-label="Preparing your machine"
        aria-valuenow={pct}
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuetext={`${done} of ${counted.length} steps done`}
        className="h-2.5 overflow-hidden rounded-full bg-surface2"
      >
        <div className="h-full rounded-full bg-accent" style={{ width: `${pct}%` }} />
      </div>
      <ol className="m-0 flex list-none flex-col gap-3.5 p-0">
        {lab.steps.map((s) => (
          <li key={s.id} className={`flex items-center gap-3 text-[15px] ${s.state === 'active' ? 'font-bold' : ''}`}>
            <StepMark state={s.state} />
            <span className={`flex-1 ${s.state === 'waiting' || s.state === 'skipped' ? 'text-muted' : 'text-fg'}`}>{STEP_LABELS[s.id]}</span>
            {s.id === 'key' && s.state === 'skipped' && <span className="font-mono text-xs text-muted">no SSH key on file</span>}
          </li>
        ))}
      </ol>
      <div className="flex flex-col gap-1 text-[13px] leading-[1.55] text-muted">
        {note ?? (
          <>
            <span>Started from your terminal? This page and dojo start show the same progress.</span>
            {!lab.from_pool && <span>A new machine takes up to a minute and a half.</span>}
          </>
        )}
      </div>
    </section>
  );
}

// What `dojo start` prints for the same lab (3.11, CLI), so the page and the terminal read alike.
export function CliMirror({ lab, username, command }: { lab: Pick<HostedLab, 'state' | 'steps'>; username: string; command: string }) {
  const counted = lab.steps.filter((s) => s.state !== 'skipped');
  const lines = lab.steps.flatMap((s) => {
    if (s.state === 'done') return [{ mark: '✓', text: STEP_CLI_DONE[s.id], tone: 'text-ok' }];
    if (s.state === 'skipped') return [{ mark: '–', text: 'No SSH key on file, so none was added', tone: 'text-termmute' }];
    if (s.state === 'active') return [{ mark: '⠋', text: `${STEP_LABELS[s.id].toLowerCase()} (${counted.findIndex((c) => c.id === s.id) + 1}/${counted.length})`, tone: 'text-[#8fa7f2]' }];
    return [];
  });
  return (
    <figure className="m-0 hidden overflow-hidden rounded-xl border border-termline bg-term font-mono md:block">
      <figcaption className="bg-termbar px-3 py-[9px] text-xs text-termmute">same thing in the CLI</figcaption>
      <div aria-hidden="true" className="px-4 py-3.5 text-[13px] leading-[1.75] text-termfg">
        <div>
          <span className="text-[#6fcf97]">{username}@laptop</span>
          <span className="text-termmute">:</span>
          <span className="text-[#8fa7f2]">~/dojo</span>
          <span className="text-termmute">$ </span>{command}
        </div>
        {lab.state === 'queued' && <div>All hosted machines are busy.</div>}
        {lines.map((l) => (
          <div key={l.text}>
            <span className={l.tone}>{l.mark}</span> {l.text}
          </div>
        ))}
      </div>
    </figure>
  );
}

export function Why() {
  return (
    <section aria-labelledby="lab-why" className={`${card} gap-3`}>
      <h2 id="lab-why" className="m-0 text-xs font-bold tracking-[0.8px] text-muted uppercase">
        Why a hosted machine
      </h2>
      <ul className="m-0 flex list-none flex-col gap-3 p-0">
        {WHY.map((t) => (
          <li key={t} className="flex items-start gap-2.5 text-sm leading-[1.45]">
            <Tick />
            <span>{t}</span>
          </li>
        ))}
      </ul>
    </section>
  );
}

function Frame({ title, tag, headingRef, children, aside = true }: { title: string; tag?: ReactNode; headingRef: Ref<HTMLHeadingElement>; children: ReactNode; aside?: boolean }) {
  return (
    <div className="flex flex-col gap-5 md:gap-6">
      <div className="flex flex-wrap items-center gap-3">
        <span className="inline-flex h-[26px] items-center rounded-md bg-accentsoft px-2.5 text-xs font-bold whitespace-nowrap text-accentink">Hosted lab</span>
        {tag}
      </div>
      <Headline text={title} headingRef={headingRef} />
      <div className={aside ? 'grid items-start gap-5 md:grid-cols-[1fr_420px] md:gap-6' : ''}>{children}</div>
    </div>
  );
}

/** H1 for a hosted lab (technical-design 3.11): one lab at a time, so the route has no id. */
export function LabPage({ me }: { me: Me }) {
  return (
    <AppFrame me={me}>
      <LabBody me={me} />
    </AppFrame>
  );
}

function LabBody({ me }: { me: Me }) {
  const queryClient = useQueryClient();
  // A ready or running lab is read every minute so `idle_stop_at` stays fresh (3.12).
  const lab = useQuery({
    queryKey: LAB_KEY,
    queryFn: fetchLab,
    retry: false,
    refetchInterval: (q) => (q.state.data?.state === 'ready' || q.state.data?.state === 'running' ? 60_000 : false),
  });
  const data = lab.data;
  const open = me.hosted_open === true;
  const headingRef = useRef<HTMLHeadingElement>(null);
  const seen = useRef<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState('');
  const [reporting, setReporting] = useState(false);

  // When the state changes under the learner's hands (the button they pressed is gone), focus moves to the new heading.
  // Ready to running is the learner's own typing: focus stays in the terminal.
  const stateNow = lab.isSuccess ? `${data?.id ?? 'none'}:${data?.state === 'running' ? 'ready' : (data?.state ?? 'none')}` : null;
  useEffect(() => {
    if (stateNow === null) return;
    if (seen.current !== null && seen.current !== stateNow) headingRef.current?.focus();
    seen.current = stateNow;
  }, [stateNow]);

  // A 401 on the read ends the session the same way a 401 on a button does.
  const signedOut = lab.error instanceof ReadError && lab.error.reason === 'signed_out';
  useEffect(() => {
    if (signedOut) queryClient.setQueryData(ME_KEY, null);
  }, [signedOut, queryClient]);

  function settle(result: LabResult) {
    setBusy(false);
    if (result.ok) {
      setProblem('');
      queryClient.setQueryData(LAB_KEY, result.lab);
      return;
    }
    if (result.reason === 'signed_out') {
      queryClient.setQueryData(ME_KEY, null);
      return;
    }
    // Someone else's start won the race: show whichever lab is running.
    if (result.reason === 'lab_open') void queryClient.invalidateQueries({ queryKey: LAB_KEY });
    setProblem(result.reason === 'hours_used' ? hoursUsedText(me.quota) : LAB_MESSAGES[result.reason]);
  }

  async function act(run: () => Promise<LabResult>) {
    setBusy(true);
    setProblem('');
    settle(await run());
  }

  const live = <p id="lab-live" role="status" aria-live="polite" className="sr-only">{announcement(data ?? null)}</p>;
  const alert = (
    <p role="alert" className="m-0 text-sm font-semibold text-bad empty:hidden">
      {problem}
    </p>
  );
  const back = (
    <Link to="/today" className={ghostBtn}>
      Back to Today
    </Link>
  );

  if (lab.isPending) {
    return (
      <p role="status" className="m-0 text-muted">
        Loading...
      </p>
    );
  }
  if (lab.isError) {
    return (
      <div role="alert" className="flex flex-col items-start gap-3">
        <h1 className="m-0 text-[32px] font-extrabold">Your hosted machine</h1>
        <p className="m-0 text-bad">{lab.error instanceof ReadError ? READ_MESSAGES[lab.error.reason] : READ_MESSAGES.failed}</p>
        <button type="button" onClick={() => void lab.refetch()} className={ghostBtn}>
          Retry
        </button>
      </div>
    );
  }

  const tag = data && <span className="font-mono text-[13px] text-muted">{data.item_id}</span>;
  const aside = (
    <div className="flex flex-col gap-5">
      <Why />
      <div className="max-md:order-first">
        <Mentor>Read the ticket while it starts. Then open the terminal and look around before you touch anything.</Mentor>
      </div>
    </div>
  );

  if (!data) {
    return (
      <>
        {live}
        <Frame title={open ? 'No hosted machine running.' : 'Hosted labs are coming soon'} headingRef={headingRef} aside={false}>
          <section className={`${card} items-start`}>
            <p className="m-0 text-[15px] leading-[1.55] text-fg2">
              {open ? 'Start one from a ticket and it shows up here.' : 'Hosted machines are not open yet. Your labs run on your own computer for now, and we will tell you here when this changes.'}
            </p>
            {back}
          </section>
        </Frame>
      </>
    );
  }

  const retry = (label: string) =>
    open ? (
      <button type="button" disabled={busy} aria-busy={busy} onClick={() => void act(() => startLab(data.item_id))} className={primaryBtn}>
        {busy ? 'Starting...' : label}
      </button>
    ) : (
      <p className="m-0 text-sm text-muted">Hosted labs are coming soon.</p>
    );

  let body: ReactNode;
  let title = 'Getting your machine ready';

  if (data.state === 'queued') {
    body = (
      <>
        <div className="flex flex-col gap-4">
          <section aria-labelledby="lab-queue" className={card}>
            <h2 id="lab-queue" className="m-0 text-[17px] font-extrabold">
              {data.queue_position ? `You are number ${data.queue_position} in line` : 'You are in line'}
            </h2>
            <p className="m-0 text-[15px] leading-[1.55] text-fg2">All hosted machines are busy. You are number {data.queue_position ?? '?'} in line; we will start yours as soon as one frees up.</p>
            <p className="m-0 text-[13px] text-muted">Started from your terminal? This page and dojo start show the same place in line.</p>
            <div className="flex flex-wrap items-center gap-3">
              <button type="button" disabled={busy} aria-busy={busy} onClick={() => void act(stopLab)} className={ghostBtn}>
                {busy ? 'Canceling...' : 'Cancel'}
              </button>
              {alert}
            </div>
          </section>
          <CliMirror lab={data} username={me.username} command={`dojo start ${data.item_id} --hosted`} />
        </div>
        {aside}
      </>
    );
  } else if (data.state === 'preparing') {
    body = (
      <>
        <div className="flex flex-col gap-4">
          <Steps lab={data} />
          <CliMirror lab={data} username={me.username} command={`dojo start ${data.item_id} --hosted`} />
        </div>
        {aside}
      </>
    );
  } else if (data.state === 'ready' || data.state === 'running') {
    title = 'Your machine is ready';
    const stop = (
      <>
        <button type="button" disabled={busy} aria-busy={busy} onClick={() => void act(stopLab)} className={ghostBtn}>
          {busy ? 'Stopping...' : 'Stop'}
        </button>
        {alert}
      </>
    );
    body = <HostedMachine lab={data} stop={stop} onEnded={() => void queryClient.invalidateQueries({ queryKey: LAB_KEY })} />;
  } else if (data.state === 'stopping' || data.state === 'ended') {
    const out = endedOutcome(data.end_reason, me.quota);
    title = out.title.replace(/\.$/, '');
    body = (
      <>
        <section aria-labelledby="lab-ended" className={card}>
          <h2 id="lab-ended" className="m-0 text-[17px] font-extrabold">
            {data.state === 'stopping' ? 'Stopping your machine.' : out.title}
          </h2>
          <p className="m-0 text-[15px] leading-[1.55] text-fg2">{data.state === 'stopping' ? 'Your work in the repo is safe.' : out.detail}</p>
          {data.state === 'ended' && (
            <div className="flex flex-wrap items-center gap-3">
              {data.end_reason !== 'quota' && retry('Start again')}
              {back}
              {alert}
            </div>
          )}
        </section>
        {aside}
      </>
    );
  } else {
    const out = failedOutcome(data.end_reason);
    title = out.title.replace(/\.$/, '');
    body = (
      <>
        <section aria-labelledby="lab-failed" className={card}>
          <h2 id="lab-failed" className="m-0 text-[17px] font-extrabold">
            {out.title}
          </h2>
          <p className="m-0 text-[15px] leading-[1.55] text-fg2">{out.detail}</p>
          <div className="flex flex-wrap items-center gap-3">
            {retry('Try again')}
            {out.reportable && (
              <button type="button" onClick={() => setReporting(true)} className={ghostBtn}>
                Report
              </button>
            )}
            {back}
            {alert}
          </div>
        </section>
        {aside}
      </>
    );
  }

  return (
    <>
      {live}
      <Frame title={title} tag={tag} headingRef={headingRef} aside={data.state !== 'ready' && data.state !== 'running'}>
        {body}
      </Frame>
      {reporting && <ReportDialog kind="broken_ticket" itemId={data.item_id} onClose={() => setReporting(false)} onSignedOut={() => queryClient.setQueryData(ME_KEY, null)} />}
    </>
  );
}
