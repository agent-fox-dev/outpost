/**
 * The page's one stream of events: GET /api/v1/events read with fetch and
 * the bearer key, of every event the member may see. Views subscribe with a
 * filter and get the events that match; the stream opens with the first
 * subscriber and closes with the last. After a drop it reconnects at once,
 * and after a failed attempt waits 1, 2, 4 and then 5 s, each time with the
 * id of the last event it had. When the server no longer has that event
 * (410), every view reloads its data and the stream starts afresh.
 */
import { toast } from 'sonner';
import { navigate } from './router';

/** One event, as the API sends it. */
interface StreamEvent {
  id: number;
  at: string;
  type: string;
  task_number?: number;
  workspace_id?: string;
  data: Record<string, unknown>;
}

/**
 * Which events a view wants: the types (a type ending in '*' is a prefix),
 * a task's, an item's; every one given must match.
 */
interface Filter {
  types?: string[];
  task?: number;
  item?: number;
}

type Handler = (event: StreamEvent) => void;

/** The waits, in seconds, after the first failed attempts; then the last. */
const BACKOFF = [1, 2, 4, 5];

const subscribers = new Set<{ filter: Filter; handler: Handler }>();
const reloads = new Set<() => void>();

let lastId: number | undefined;
let running: AbortController | undefined;
let timer: ReturnType<typeof setTimeout> | undefined;
let failures = 0;

/** The number of the item an event names, if any. */
function itemOf(event: StreamEvent): number | undefined {
  const { data } = event;
  if (event.type.startsWith('item.') && typeof data.number === 'number') return data.number;
  const item = data.item;
  if (typeof item === 'number') return item;
  if (item && typeof item === 'object') {
    const number = (item as { number?: unknown }).number;
    if (typeof number === 'number') return number;
  }
  if (typeof data.item_number === 'number') return data.item_number;
  return undefined;
}

function matches(filter: Filter, event: StreamEvent): boolean {
  if (
    filter.types &&
    !filter.types.some((t) =>
      t.endsWith('*') ? event.type.startsWith(t.slice(0, -1)) : event.type === t,
    )
  ) {
    return false;
  }
  if (filter.task !== undefined && event.task_number !== filter.task) return false;
  if (filter.item !== undefined && itemOf(event) !== filter.item) return false;
  return true;
}

function deliver(event: StreamEvent) {
  if (lastId !== undefined && event.id <= lastId) return;
  lastId = event.id;
  for (const { filter, handler } of [...subscribers]) {
    if (matches(filter, event)) handler(event);
  }
}

/** Opens the stream again after ms. */
function schedule(ms: number) {
  clearTimeout(timer);
  timer = setTimeout(() => void connect(), ms);
}

/** Waits before the next attempt, longer after each failure. */
function retry() {
  const wait = BACKOFF[Math.min(failures, BACKOFF.length - 1)] as number;
  failures++;
  schedule(wait * 1000);
}

/** Reads the server-sent events of the body until it ends. */
async function read(body: ReadableStream<Uint8Array>, signal: AbortSignal) {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buffer = '';
  let fields: { id?: string; event?: string; data: string[] } = { data: [] };
  while (!signal.aborted) {
    const { done, value } = await reader.read();
    if (done) return;
    buffer += decoder.decode(value, { stream: true });
    let end: number;
    while ((end = buffer.indexOf('\n')) >= 0) {
      const line = buffer.slice(0, end).replace(/\r$/, '');
      buffer = buffer.slice(end + 1);
      if (line === '') {
        if (fields.data.length > 0) {
          const event = JSON.parse(fields.data.join('\n')) as StreamEvent;
          if (fields.id !== undefined) event.id = Number(fields.id);
          deliver(event);
        }
        fields = { data: [] };
      } else if (!line.startsWith(':')) {
        const at = line.indexOf(':');
        const name = at < 0 ? line : line.slice(0, at);
        const value = at < 0 ? '' : line.slice(at + 1).replace(/^ /, '');
        if (name === 'id') fields.id = value;
        else if (name === 'event') fields.event = value;
        else if (name === 'data') fields.data.push(value);
      }
    }
  }
}

async function connect() {
  clearTimeout(timer);
  if (subscribers.size === 0) return;
  const key = window.localStorage.getItem('outpost.key');
  if (!key) return;
  const controller = new AbortController();
  running = controller;
  const headers = new Headers({ Authorization: `Bearer ${key}`, Accept: 'text/event-stream' });
  if (lastId !== undefined) headers.set('Last-Event-ID', String(lastId));
  let response: Response;
  try {
    response = await fetch('/api/v1/events', { headers, signal: controller.signal });
  } catch {
    if (running === controller) retry();
    return;
  }
  if (running !== controller) return;
  if (response.status === 401) {
    window.localStorage.removeItem('outpost.key');
    window.sessionStorage.setItem(
      'outpost.returnTo',
      window.location.pathname + window.location.search,
    );
    navigate('/ui/signin');
    return;
  }
  if (response.status === 410) {
    // The events since the last one seen are gone: every view reads its
    // data again, and the stream starts from now.
    lastId = undefined;
    failures = 0;
    toast('Some updates were missed; the page was reloaded');
    for (const reload of [...reloads]) reload();
    schedule(0);
    return;
  }
  if (!response.ok || !response.body) {
    retry();
    return;
  }
  failures = 0;
  try {
    await read(response.body, controller.signal);
  } catch {
    // A drop: the read ends as a closed stream does.
  }
  if (running === controller && !controller.signal.aborted) schedule(0);
}

function stop() {
  clearTimeout(timer);
  running?.abort();
  running = undefined;
}

/**
 * Calls handler with each event that matches filter, from now on, and
 * returns the function that stops it. Call it from a useEffect and the
 * returned function on unmount.
 */
export function subscribe(filter: Filter, handler: Handler): () => void {
  const entry = { filter, handler };
  subscribers.add(entry);
  if (!running) void connect();
  return () => {
    subscribers.delete(entry);
    if (subscribers.size === 0) stop();
  };
}

/**
 * Calls reload when events were missed (the stream answered 410), for the
 * view to read its data again; returns the function that stops it.
 */
export function onGone(reload: () => void): () => void {
  reloads.add(reload);
  return () => {
    reloads.delete(reload);
  };
}
