import { useEffect, useState } from 'react';
import { toast } from 'sonner';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Label } from '@/components/ui/label';
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select';
import { Spinner } from '@/components/ui/spinner';
import { api } from '../api';
import { useConfirm } from '../confirm';
import { Link, navigate } from '../router';
import { onGone, subscribe } from '../stream';

/** An item, as the API answers it. */
interface Item {
  number: number;
  title: string;
  text: string;
  kind: string;
  state: string;
  hold: string | null;
  owner: { id: string; username: string };
  workspace: { id: string; name: string };
  branch: string;
}

interface Version {
  version: number;
  sha: string;
  gate: string;
  gate_summary: string;
  review: string;
  review_summary: string;
}

interface Land {
  version: number;
  attempt: number;
  result: string;
  reason: string;
}

interface ThreadEntry {
  type: 'notice' | 'note';
  id: string;
  text: string;
  author?: { username: string };
}

/** An open request or decision of the inbox. */
interface Ask {
  type: 'request' | 'decision';
  id: string;
  item_ref: string | null;
  kind: string;
  text: string;
  options: string[];
}

/** The item states GET /items filters by. */
const STATES = [
  'new',
  'planning',
  'ready',
  'implementing',
  'reviewing',
  'landing',
  'verifying',
  'publishing',
  'done',
  'abandoned',
];

/** The page's query parameters GET /items takes, in the page's order. */
const FILTERS = ['state', 'workspace', 'mine'];

const message = (e: unknown) => (e instanceof Error ? e.message : String(e));

/** The items list, filtered as the page's query says. */
export function Items({ search }: { search: string }) {
  const params = new URLSearchParams(search);
  const [items, setItems] = useState<Item[]>();
  const [workspaces, setWorkspaces] = useState<string[]>([]);
  const [failure, setFailure] = useState<string>();
  const [reloads, setReloads] = useState(0);

  useEffect(() => {
    let live = true;
    const query: Record<string, string> = {};
    for (const [name, value] of new URLSearchParams(search)) {
      if (FILTERS.includes(name) && value !== '') query[name] = value;
    }
    Promise.all([
      api<{ items: Item[] }>('GET', '/items', undefined, query),
      api<{ workspaces: { name: string }[] }>('GET', '/workspaces'),
    ]).then(
      ([i, w]) => {
        if (!live) return;
        setItems(i.items);
        setWorkspaces(w.workspaces.map((x) => x.name));
        setFailure(undefined);
      },
      (e: unknown) => live && setFailure(message(e)),
    );
    return () => {
      live = false;
    };
  }, [search, reloads]);

  useEffect(() => subscribe({ types: ['item.*'] }, () => setReloads((r) => r + 1)), []);
  useEffect(() => onGone(() => setReloads((r) => r + 1)), []);

  const filter = (name: string, value: string) => {
    const next = new URLSearchParams(search);
    if (value === '') next.delete(name);
    else next.set(name, value);
    const q = next.toString();
    navigate(q ? `/ui/items?${q}` : '/ui/items');
  };

  return (
    <div className="sections">
      <h1>Items</h1>
      <div className="inline-form">
        <Label htmlFor="state">State</Label>
        <NativeSelect
          id="state"
          name="state"
          value={params.get('state') ?? ''}
          onChange={(e) => filter('state', e.target.value)}
        >
          <NativeSelectOption value="">Any</NativeSelectOption>
          {STATES.map((s) => (
            <NativeSelectOption key={s} value={s}>
              {s}
            </NativeSelectOption>
          ))}
        </NativeSelect>
        <Label htmlFor="workspace">Workspace</Label>
        <NativeSelect
          id="workspace"
          name="workspace"
          value={params.get('workspace') ?? ''}
          onChange={(e) => filter('workspace', e.target.value)}
        >
          <NativeSelectOption value="">Any</NativeSelectOption>
          {workspaces.map((w) => (
            <NativeSelectOption key={w} value={w}>
              {w}
            </NativeSelectOption>
          ))}
        </NativeSelect>
        <Label htmlFor="mine">Owner</Label>
        <NativeSelect
          id="mine"
          name="mine"
          value={params.get('mine') === 'true' ? 'true' : ''}
          onChange={(e) => filter('mine', e.target.value)}
        >
          <NativeSelectOption value="">Everyone</NativeSelectOption>
          <NativeSelectOption value="true">You</NativeSelectOption>
        </NativeSelect>
      </div>
      {failure && <p className="notice">{failure}</p>}
      {!items && !failure && <Spinner className="mx-auto" />}
      {items && items.length === 0 && <p className="empty">No items.</p>}
      {items && items.length > 0 && (
        <ul className="list-box">
          {items.map((i) => (
            <li key={i.number} className="list-row">
              <Link to={`/ui/items/${i.number}`}>
                {i.number} {i.title}
              </Link>{' '}
              <Badge variant="secondary">{i.state}</Badge>{' '}
              <span className="muted">
                {i.workspace.name} · {i.owner.username}
              </span>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

/** Everything the item view shows, read afresh. */
async function readItem(n: number) {
  const [item, versions, lands, thread, inbox] = await Promise.all([
    api<Item>('GET', `/items/${n}`),
    api<Version[]>('GET', `/items/${n}/versions`),
    api<Land[]>('GET', `/items/${n}/lands`),
    api<{ entries: ThreadEntry[] }>('GET', `/items/${n}/thread`),
    api<{ needs_you: Ask[] }>('GET', '/me/inbox'),
  ]);
  return {
    item,
    versions,
    lands,
    thread: thread.entries,
    asks: inbox.needs_you.filter((a) => a.item_ref === String(n)),
  };
}

type View = Awaited<ReturnType<typeof readItem>>;

/**
 * An item's view: its state, thread, versions with their checks, lands
 * and the viewer's open decisions, read again when the item moves or a
 * notification names it.
 */
export function ItemView({ n }: { n: number }) {
  const confirm = useConfirm();
  const [view, setView] = useState<View>();
  const [failure, setFailure] = useState<string>();
  const [reloads, setReloads] = useState(0);

  useEffect(() => {
    let live = true;
    readItem(n).then(
      (v) => {
        if (!live) return;
        setView(v);
        setFailure(undefined);
      },
      (e: unknown) => live && setFailure(message(e)),
    );
    return () => {
      live = false;
    };
  }, [n, reloads]);

  useEffect(() => {
    const reload = () => setReloads((r) => r + 1);
    const moves = subscribe({ types: ['item.*'], item: n }, reload);
    const notices = subscribe({ types: ['notification.*'] }, (event) => {
      if (event.data.link === `/items/${n}`) reload();
    });
    const gone = onGone(reload);
    return () => {
      moves();
      notices();
      gone();
    };
  }, [n]);

  const discard = async () => {
    const yes = await confirm({
      title: `Discard item ${n}?`,
      description: 'The item is abandoned: its session stops and its open decisions are cancelled.',
      action: 'Discard',
    });
    if (!yes) return;
    try {
      await api('POST', `/items/${n}/abandon`);
      toast(`Item ${n} discarded`);
      setReloads((r) => r + 1);
    } catch (e) {
      toast.error(`Discarding failed: ${message(e)}`);
    }
  };

  if (!view) {
    return failure ? (
      <div className="blankslate">
        <h1>Item {n}</h1>
        <p className="muted">{failure}</p>
      </div>
    ) : (
      <Spinner className="mx-auto" />
    );
  }
  const { item, versions, lands, thread, asks } = view;
  const ended = item.state === 'done' || item.state === 'abandoned';
  return (
    <div className="sections">
      <h1>
        <Link to="/ui/items">Items</Link> / {item.number} {item.title}
      </h1>
      <p className="meta-line">
        <span>
          <Badge>{item.state}</Badge>
        </span>
        {item.hold && <span>{item.hold.replace('_', ' ')}</span>}
        <span>{item.kind}</span>
        <span>{item.workspace.name}</span>
        <span>{item.owner.username}</span>
        <span>{item.branch}</span>
      </p>
      <p>{item.text}</p>
      {!ended && (
        <div className="actions">
          <Button variant="destructive" size="sm" onClick={() => void discard()}>
            Discard
          </Button>
        </div>
      )}
      <h2>Decisions</h2>
      {asks.length === 0 ? (
        <p className="empty">No decisions for you</p>
      ) : (
        <ul className="list-box">
          {asks.map((a) => (
            <li key={a.id} className="list-row">
              {a.text}{' '}
              {a.options.map((o) => (
                <Badge key={o} variant="outline">
                  {o}
                </Badge>
              ))}{' '}
              <Link to="/ui/inbox">Answer</Link>
            </li>
          ))}
        </ul>
      )}
      <h2>Versions</h2>
      {versions.length === 0 ? (
        <p className="empty">No version yet.</p>
      ) : (
        <ul className="list-box">
          {versions.map((v) => (
            <li key={v.version} className="list-row">
              {`version ${v.version} · gate ${v.gate} · review ${v.review}`}{' '}
              <span className="muted">{v.sha.slice(0, 10)}</span>
            </li>
          ))}
        </ul>
      )}
      <h2>Lands</h2>
      {lands.length === 0 ? (
        <p className="empty">Not landed yet.</p>
      ) : (
        <ul className="list-box">
          {lands.map((l) => (
            <li key={l.attempt} className="list-row">
              {`attempt ${l.attempt} · ${l.result}`}{' '}
              <span className="muted">
                version {l.version}
                {l.reason ? ` · ${l.reason}` : ''}
              </span>
            </li>
          ))}
        </ul>
      )}
      <h2>Thread</h2>
      {thread.length === 0 ? (
        <p className="empty">Nothing yet.</p>
      ) : (
        <ol className="list-box">
          {thread.map((e) => (
            <li key={e.id} className={e.type === 'notice' ? 'list-row muted' : 'list-row'}>
              {e.author ? <strong>{e.author.username}</strong> : null} {e.text}
            </li>
          ))}
        </ol>
      )}
    </div>
  );
}
