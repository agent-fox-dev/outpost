/** A line of a transcript, by its place in it. */
interface Numbered {
  seq: number;
}

/**
 * The transcript as read, followed by the lines the stream brought while
 * the read was on its way, as far as they follow on without a gap: the
 * line after a gap reads the missing ones again.
 */
export function merge<T extends Numbered>(read: T[], live: T[]): T[] {
  const out = [...read];
  let last = out.at(-1)?.seq ?? 0;
  for (const line of live) {
    if (line.seq <= last) continue;
    if (line.seq !== last + 1) break;
    out.push(line);
    last = line.seq;
  }
  return out;
}
