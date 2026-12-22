import { useEffect, useState } from 'react';
import { Alert, AlertDescription } from '@/components/ui/alert';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Label } from '@/components/ui/label';
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select';
import { Spinner } from '@/components/ui/spinner';
import { Textarea } from '@/components/ui/textarea';
import { api } from '../api';
import { Link } from '../router';
import { onGone, subscribe } from '../stream';

/** An open request or decision, as GET /me/inbox lists it. */
interface Ask {
  type: 'request' | 'decision';
  id: string;
  task_number: number | null;
  item_ref: string | null;
  kind: string;
  text: string;
  options: string[];
  to: { id: string; username: string };
  created_at: string;
}

interface Mention {
  id: string;
  task_number: number;
  by: { username: string };
  kind: string;
  excerpt: string;
}

interface Done {
  id: string;
  item_number: number;
  change: { number: number; url: string } | null;
  commit: string;
  tokens: number;
}

interface InboxData {
  needs_you: Ask[];
  waiting_on: Ask[];
  mentions?: Mention[];
  done?: Done[];
}

/** The forms an answer can be written down in; none sends no record. */
const RECORDS = ['none', 'adr', 'steering', 'decision'];

const message = (e: unknown) => (e instanceof Error ? e.message : String(e));

/** What an ask is about, linked. */
function About({ ask }: { ask: Ask }) {
  if (ask.item_ref) return <Link to={`/ui/items/${ask.item_ref}`}>item {ask.item_ref}</Link>;
  if (ask.task_number !== null)
    return <Link to={`/ui/tasks/${ask.task_number}`}>task {ask.task_number}</Link>;
  return null;
}

/**
 * One request or decision to answer: its options as buttons (a question
 * takes a written answer), a decision's comment, and the form to record
 * the answer in. A refused answer's message stays beside it.
 */
function AskCard({ ask, onAnswered }: { ask: Ask; onAnswered: (id: string) => void }) {
  const [record, setRecord] = useState('none');
  const [comment, setComment] = useState('');
  const [text, setText] = useState('');
  const [busy, setBusy] = useState(false);
  const [refusal, setRefusal] = useState<string>();

  const answer = async (choice: string) => {
    const body: Record<string, unknown> =
      ask.type === 'decision' ? { option: choice } : { answer: choice };
    if (ask.type === 'decision' && comment.trim() !== '') body.comment = comment;
    if (record !== 'none') body.record = { form: record };
    setBusy(true);
    try {
      if (ask.type === 'decision') await api('POST', `/decisions/${ask.id}/answer`, body);
      else await api('POST', `/requests/${ask.id}/answer`, body);
      onAnswered(ask.id);
    } catch (e) {
      setRefusal(message(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Card data-ask={ask.id}>
      <CardHeader>
        <CardTitle>{ask.text}</CardTitle>
        <CardDescription>
          {ask.type} · {ask.kind} · <About ask={ask} />
        </CardDescription>
      </CardHeader>
      <CardContent className="sections">
        {ask.type === 'decision' && (
          <Textarea
            name="comment"
            aria-label="Comment"
            placeholder="Comment (optional)"
            value={comment}
            onChange={(e) => setComment(e.target.value)}
          />
        )}
        {ask.options.length === 0 && (
          <Textarea
            name="answer"
            aria-label="Answer"
            placeholder="Your answer"
            value={text}
            onChange={(e) => setText(e.target.value)}
          />
        )}
        <div className="inline-form">
          <Label htmlFor={`record-${ask.id}`}>Record as</Label>
          <NativeSelect
            id={`record-${ask.id}`}
            name="record"
            value={record}
            onChange={(e) => setRecord(e.target.value)}
          >
            {RECORDS.map((r) => (
              <NativeSelectOption key={r} value={r}>
                {r}
              </NativeSelectOption>
            ))}
          </NativeSelect>
        </div>
        <div className="actions">
          {ask.options.map((o) => (
            <Button
              key={o}
              data-option={o}
              size="sm"
              variant="outline"
              disabled={busy}
              onClick={() => void answer(o)}
            >
              {o}
            </Button>
          ))}
          {ask.options.length === 0 && (
            <Button
              size="sm"
              disabled={busy || text.trim() === ''}
              onClick={() => void answer(text)}
            >
              Answer
            </Button>
          )}
        </div>
        {refusal && (
          <Alert variant="destructive">
            <AlertDescription>{refusal}</AlertDescription>
          </Alert>
        )}
      </CardContent>
    </Card>
  );
}

/**
 * The needs-you list: what the member is asked, oldest first, answered in
 * place; their mentions and finished items, dismissed; and what their
 * tasks wait on from others. It is read again on every notification.
 */
export function Inbox() {
  const [data, setData] = useState<InboxData>();
  const [failure, setFailure] = useState<string>();
  const [reloads, setReloads] = useState(0);

  useEffect(() => {
    let live = true;
    api<InboxData>('GET', '/me/inbox').then(
      (d) => {
        if (!live) return;
        setData(d);
        setFailure(undefined);
      },
      (e: unknown) => live && setFailure(message(e)),
    );
    return () => {
      live = false;
    };
  }, [reloads]);

  useEffect(() => subscribe({ types: ['notification.*'] }, () => setReloads((r) => r + 1)), []);
  useEffect(() => onGone(() => setReloads((r) => r + 1)), []);

  const drop = (section: 'needs_you' | 'mentions' | 'done', id: string) =>
    setData((d) => d && { ...d, [section]: (d[section] ?? []).filter((e) => e.id !== id) });

  const dismiss = async (section: 'mentions' | 'done', id: string) => {
    try {
      if (section === 'mentions') await api('DELETE', `/me/mentions/${id}`);
      else await api('DELETE', `/me/done/${id}`);
      drop(section, id);
    } catch (e) {
      setFailure(message(e));
    }
  };

  if (!data) {
    return failure ? <p className="notice">{failure}</p> : <Spinner className="mx-auto" />;
  }
  const mentions = data.mentions ?? [];
  const done = data.done ?? [];
  return (
    <div className="sections">
      <h1>Needs you</h1>
      {failure && <p className="notice">{failure}</p>}
      <section className="sections" data-section="needs-you">
        {data.needs_you.length === 0 ? (
          <p className="empty">Nothing needs you.</p>
        ) : (
          data.needs_you.map((a) => (
            <AskCard key={a.id} ask={a} onAnswered={(id) => drop('needs_you', id)} />
          ))
        )}
      </section>
      {mentions.length > 0 && (
        <section className="sections" data-section="mentions">
          <h2>Mentions</h2>
          {mentions.map((m) => (
            <Card key={m.id} data-mention={m.id}>
              <CardHeader>
                <CardTitle>
                  {m.by.username} on{' '}
                  <Link to={`/ui/tasks/${m.task_number}`}>task {m.task_number}</Link>
                </CardTitle>
                <CardDescription>{m.kind}</CardDescription>
              </CardHeader>
              <CardContent className="sections">
                <p>{m.excerpt}</p>
                <div className="actions">
                  <Button
                    size="sm"
                    variant="outline"
                    onClick={() => void dismiss('mentions', m.id)}
                  >
                    Dismiss
                  </Button>
                </div>
              </CardContent>
            </Card>
          ))}
        </section>
      )}
      {done.length > 0 && (
        <section className="sections" data-section="done">
          <h2>Done</h2>
          {done.map((d) => (
            <Card key={d.id} data-done={d.id}>
              <CardHeader>
                <CardTitle>
                  <Link to={`/ui/items/${d.item_number}`}>Item {d.item_number}</Link> is done
                </CardTitle>
                <CardDescription>
                  {d.change ? `change ${d.change.number}, ` : ''}commit {d.commit.slice(0, 7)},{' '}
                  {d.tokens} tokens
                </CardDescription>
              </CardHeader>
              <CardContent>
                <div className="actions">
                  <Button size="sm" variant="outline" onClick={() => void dismiss('done', d.id)}>
                    Dismiss
                  </Button>
                </div>
              </CardContent>
            </Card>
          ))}
        </section>
      )}
      <section className="sections" data-section="waiting-on">
        <h2>Waiting on</h2>
        {data.waiting_on.length === 0 ? (
          <p className="empty">Nobody owes you an answer.</p>
        ) : (
          <ul className="list-box">
            {data.waiting_on.map((a) => (
              <li key={a.id} className="list-row">
                {a.text} <span className="muted">{a.to.username}</span> <About ask={a} />
              </li>
            ))}
          </ul>
        )}
      </section>
    </div>
  );
}
