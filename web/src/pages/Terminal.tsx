import { useEffect, useRef, useState } from 'react';
import { FitAddon } from '@xterm/addon-fit';
import { Terminal as XTerm, type ITheme } from '@xterm/xterm';
import '@xterm/xterm/css/xterm.css';
import { api } from '../api';
import { Link } from '../router';

const message = (e: unknown) => (e instanceof Error ? e.message : String(e));

const hex = (v: number) => v.toString(16).padStart(2, '0');

/**
 * The theme's colour as a hex string, read from a probe element styled
 * with the variable and drawn on a canvas, so that whatever syntax the
 * theme writes its colours in reaches xterm in one it parses. An alpha
 * below 1 is appended as a fourth byte.
 */
function colourOf(variable: string, ctx: CanvasRenderingContext2D, alpha = 1): string {
  const probe = document.createElement('span');
  probe.style.color = `var(${variable})`;
  probe.hidden = true;
  document.body.append(probe);
  const css = getComputedStyle(probe).color;
  probe.remove();
  ctx.clearRect(0, 0, 1, 1);
  ctx.fillStyle = css;
  ctx.fillRect(0, 0, 1, 1);
  const [r = 0, g = 0, b = 0] = ctx.getImageData(0, 0, 1, 1).data;
  const a = alpha < 1 ? hex(Math.round(alpha * 255)) : '';
  return '#' + hex(r) + hex(g) + hex(b) + a;
}

/** The terminal's colours, from the theme as it is now. */
function themeColours(): ITheme {
  const canvas = document.createElement('canvas');
  canvas.width = canvas.height = 1;
  const ctx = canvas.getContext('2d', { willReadFrequently: true });
  if (!ctx) return {};
  const background = colourOf('--background', ctx);
  const foreground = colourOf('--foreground', ctx);
  return {
    background,
    foreground,
    cursor: foreground,
    cursorAccent: background,
    selectionBackground: colourOf('--muted-foreground', ctx, 0.35),
  };
}

/**
 * A shell in the task's container: POST /tasks/{n}/terminal, then its
 * WebSocket, input and output in binary frames and the terminal's size in
 * a text frame {resize: {cols, rows}} whenever it changes.
 */
export function Terminal({ n }: { n: number }) {
  const host = useRef<HTMLDivElement>(null);
  const [status, setStatus] = useState('Connecting…');

  useEffect(() => {
    const el = host.current;
    if (!el) return;
    const term = new XTerm({
      cursorBlink: true,
      fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
      fontSize: 13,
    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    term.open(el);
    const recolour = () => {
      term.options.theme = themeColours();
    };
    recolour();
    const scheme = matchMedia('(prefers-color-scheme: dark)');
    scheme.addEventListener('change', recolour);

    let socket: WebSocket | undefined;
    let ended = false;
    const sendSize = () => {
      if (socket?.readyState === WebSocket.OPEN) {
        socket.send(JSON.stringify({ resize: { cols: term.cols, rows: term.rows } }));
      }
    };
    const refit = () => fit.fit();
    const encoder = new TextEncoder();
    term.onResize(sendSize);
    term.onData((data) => {
      if (socket?.readyState === WebSocket.OPEN) socket.send(encoder.encode(data));
    });
    window.addEventListener('resize', refit);
    refit();

    api<{ url: string }>('POST', `/tasks/${n}/terminal`).then(
      ({ url }) => {
        if (ended) return;
        const at = new URL(url, location.origin);
        at.protocol = at.protocol === 'https:' ? 'wss:' : 'ws:';
        const ws = new WebSocket(at.href);
        ws.binaryType = 'arraybuffer';
        ws.onopen = () => {
          setStatus('');
          refit();
          sendSize();
          term.focus();
        };
        ws.onmessage = (e: MessageEvent<ArrayBuffer | string>) =>
          term.write(typeof e.data === 'string' ? e.data : new Uint8Array(e.data));
        ws.onclose = () => {
          if (!ended) setStatus('The terminal closed.');
        };
        socket = ws;
      },
      (e: unknown) => setStatus(message(e)),
    );

    return () => {
      ended = true;
      socket?.close();
      window.removeEventListener('resize', refit);
      scheme.removeEventListener('change', recolour);
      term.dispose();
    };
  }, [n]);

  return (
    <div className="sections">
      <h1>
        <Link to="/ui/tasks">Tasks</Link> / <Link to={`/ui/tasks/${n}`}>{n}</Link> / Terminal
      </h1>
      {status && <p className="muted">{status}</p>}
      <div id="terminal" ref={host} />
    </div>
  );
}
