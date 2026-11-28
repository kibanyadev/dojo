import { useEffect, useRef, useState } from 'react';
import { Link, useParams } from 'react-router';
import { AppFrame } from '../components/AppFrame';
import { readDetail, useInboxActions, useInboxItem, type InboxDetail, type InboxItemView } from '../lib/inbox';
import type { Me } from '../lib/me';
import { READ_MESSAGES, ReadError, useBelt, useToday, type Belt, type ReadFailure } from '../lib/read';
import { ticketHref } from './Today';

const card = 'flex flex-col gap-3 rounded-2xl border border-line bg-surface p-5';
const primaryBtn =
  'inline-flex h-11 items-center justify-center rounded-[10px] bg-accent px-[18px] text-[15px] font-bold text-accentfg no-underline';
const ghostBtn =
  'inline-flex h-11 items-center justify-center rounded-[10px] border border-line bg-surface px-[18px] text-[15px] font-bold text-fg no-underline';

const MESSAGES: Record<ReadFailure, string> = { ...READ_MESSAGES, not_found: 'We could not find that.' };

const BELT_COLOR: Record<string, string> = {
  white: '#FFFFFF',
  yellow: '#E8C33A',
  orange: '#E8832A',
  green: '#2E9E5B',
  blue: '#2F6FDB',
  brown: '#7A4B2A',
  black: '#0E0F14',
};
const NUMBER_WORD = ['Zero', 'One', 'Two', 'Three', 'Four', 'Five', 'Six', 'Seven', 'Eight', 'Nine', 'Ten'];

const capitalize = (s: string) => s.slice(0, 1).toUpperCase() + s.slice(1);
const beltName = (slug: string) => `${capitalize(slug)} belt`;
const countWord = (n: number) => NUMBER_WORD[n] ?? String(n);

/** The belt as the boards draw it: a strip with one bar per mark, held ones solid. Colour is never the only signal: the label names the count. */
function BeltStrip({ belt, held, total }: { belt: string; held: number; total: number }) {
  const bar = belt === 'black' ? '#FFFFFF' : '#0E0F14';
  return (
    <div className="w-full max-w-[420px]">
      <div
        role="img"
        aria-label={`${belt} belt, ${held} of ${total} marks`}
        className="celebrate-in box-border flex h-[34px] items-center justify-end gap-1.5 rounded border border-[#C9CAC4] px-[17px]"
        style={{ background: BELT_COLOR[belt] ?? '#FFFFFF' }}
      >
        {Array.from({ length: total }, (_, i) => (
          <span key={i} className="h-7 w-[5px] rounded-[1px]" style={{ background: bar, opacity: i < held ? 1 : 0.25 }} />
        ))}
      </div>
    </div>
  );
}

function Accent({ children }: { children: string }) {
  return <span style={{ background: 'var(--hlbg)', WebkitBackgroundClip: 'text', backgroundClip: 'text', color: 'transparent' }}>{children}</span>;
}

function Heading({ children }: { children: React.ReactNode }) {
  const ref = useRef<HTMLHeadingElement>(null);
  useEffect(() => ref.current?.focus(), []);
  return (
    <h1 ref={ref} tabIndex={-1} className="m-0 text-[36px] leading-[1.06] font-extrabold tracking-[-1.2px] outline-none md:text-[52px] md:tracking-[-1.7px]">
      {children}
    </h1>
  );
}

function Check({ children }: { children: string }) {
  return (
    <li className="flex items-start gap-2.5 text-sm leading-[1.45]">
      <span className="inline-flex size-5 flex-none items-center justify-center rounded-full bg-ok text-xs font-extrabold text-white">
        <span aria-hidden="true">✓</span>
        <span className="sr-only">Done</span>
      </span>
      <span>{children}</span>
    </li>
  );
}

function Layout({ eyebrow, heading, strip, justEarned, can, action }: {
  eyebrow: string;
  heading: React.ReactNode;
  strip: React.ReactNode;
  justEarned: boolean;
  can: string[];
  action: React.ReactNode;
}) {
  return (
    <div className="relative mx-auto flex max-w-[712px] flex-col gap-3.5 md:gap-5 md:py-5">
      <div
        aria-hidden="true"
        className="pointer-events-none absolute top-[-180px] left-1/2 hidden h-[480px] w-[1000px] -translate-x-1/2 md:block"
        style={{ background: 'radial-gradient(closest-side, var(--glow), transparent)' }}
      />
      <div className="relative flex flex-col items-center gap-2.5 text-center">
        <span className="font-mono text-[13px] text-muted">{eyebrow}</span>
        {heading}
      </div>
      <div className="relative flex flex-col items-center gap-[22px] py-5 text-center">
        {strip}
        {justEarned && <span className="inline-flex h-[26px] items-center rounded-md bg-accentsoft px-2.5 text-xs font-bold text-accentink">just earned</span>}
      </div>
      {can.length > 0 && (
        <section aria-labelledby="can-h" className={`${card} relative`}>
          <h2 id="can-h" className="m-0 text-base font-extrabold">
            What you can do now
          </h2>
          <ul className="m-0 flex list-none flex-col gap-3 p-0">
            {can.map((c) => (
              <Check key={c}>{c}</Check>
            ))}
          </ul>
        </section>
      )}
      <div className="relative flex md:justify-center [&>*]:w-full md:[&>*]:w-auto">{action}</div>
    </div>
  );
}

function MarkView({ detail, belt, justEarned }: { detail: Extract<InboxDetail, { kind: 'mark' }>; belt: Belt | undefined; justEarned: boolean }) {
  const today = useToday().data;
  const same = belt?.belt === detail.belt;
  const total = same ? belt.total : detail.total;
  const held = same ? belt.held : null;
  const name = same ? belt.title : beltName(detail.belt);
  const next = today?.current ?? today?.next ?? null;
  return (
    <Layout
      eyebrow={held === null ? `${name} · ${total} marks` : `${name} · mark ${held} of ${total}`}
      heading={
        <Heading>
          Belt mark: {detail.title} <Accent>earned</Accent>
          <span className="-ml-[0.12em]">.</span>
        </Heading>
      }
      strip={held === null ? null : <BeltStrip belt={detail.belt} held={held} total={total} />}
      justEarned={justEarned}
      can={[detail.summary]}
      action={
        <Link to={next ? ticketHref(next.id) : '/today'} className={primaryBtn}>
          Next ticket
        </Link>
      }
    />
  );
}

function BeltView({ detail, belt, justEarned }: { detail: Extract<InboxDetail, { kind: 'belt' }>; belt: Belt | undefined; justEarned: boolean }) {
  const same = belt?.belt === detail.belt;
  const total = same ? belt.total : null;
  const tail = detail.next_belt ? `${beltName(detail.next_belt)} tied on` : `${beltName(detail.belt)} complete`;
  return (
    <Layout
      eyebrow={total === null ? detail.title : `${detail.title} · ${total} of ${total} marks`}
      heading={
        <Heading>
          {total === null ? null : `${countWord(total)} marks. `}
          <Accent>{tail}</Accent>
          <span className="-ml-[0.12em]">.</span>
        </Heading>
      }
      strip={total === null ? null : <BeltStrip belt={detail.belt} held={total} total={total} />}
      justEarned={justEarned}
      can={same ? belt.marks.filter((m) => m.held).map((m) => m.summary) : []}
      action={
        <Link to="/today" className={primaryBtn}>
          Back to Today
        </Link>
      }
    />
  );
}

function Failure({ reason, retry }: { reason: ReadFailure; retry: () => void }) {
  return (
    <div role="alert" className="mx-auto flex max-w-[712px] flex-col items-start gap-3 py-5">
      <h1 className="m-0 text-[28px] font-extrabold tracking-[-0.8px]">Belt</h1>
      <p className="m-0 text-bad">{MESSAGES[reason]}</p>
      {reason === 'not_found' ? (
        <Link to="/inbox" className={ghostBtn}>
          Back to the inbox
        </Link>
      ) : (
        reason !== 'suspended' && (
          <button type="button" onClick={retry} className={ghostBtn}>
            Retry
          </button>
        )
      )}
    </div>
  );
}

function Body({ id }: { id: string }) {
  const item = useInboxItem(id);
  const belt = useBelt();
  const { markRead } = useInboxActions();
  const data: InboxItemView | undefined = item.data;
  const [fresh, setFresh] = useState<boolean | null>(null);
  const marked = useRef(false);

  // "just earned" reflects the item as it was when the page opened; reading it here must not take the pill away.
  if (data && fresh === null) setFresh(!data.read);

  useEffect(() => {
    if (!data || marked.current || (data.kind !== 'mark' && data.kind !== 'belt')) return;
    marked.current = true;
    if (!data.read) void markRead(data.id);
  }, [data, markRead]);

  if (item.isPending) {
    return (
      <p role="status" className="m-0 py-5 text-center text-muted">
        Loading...
      </p>
    );
  }
  if (item.isError) {
    return <Failure reason={item.error instanceof ReadError ? item.error.reason : 'failed'} retry={() => void item.refetch()} />;
  }
  const detail = readDetail(data as InboxItemView);
  if (!detail) return <Failure reason="not_found" retry={() => undefined} />;
  const justEarned = fresh === true;
  return detail.kind === 'mark' ? (
    <MarkView detail={detail} belt={belt.data} justEarned={justEarned} />
  ) : (
    <BeltView detail={detail} belt={belt.data} justEarned={justEarned} />
  );
}

/** L7 (belt mark) and L8 (belt) at /celebrate/:id, where `:id` is the inbox item. Opening it reads the item. */
export function CelebratePage({ me }: { me: Me }) {
  const id = useParams().id ?? '';
  return <AppFrame me={me}>{id ? <Body key={id} id={id} /> : <Failure reason="not_found" retry={() => undefined} />}</AppFrame>;
}
