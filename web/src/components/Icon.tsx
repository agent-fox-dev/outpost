/**
 * The line icons of the website: 24-unit paths stroked in the text colour,
 * shown at 16 px. Add a path here for a new icon, or use one of lucide-react's
 * (already a dependency of the components in ui/).
 */
const PATHS = {
  inbox: ['M4 13h5l1 3h4l1-3h5', 'M4 13l2.5-8h11L20 13v6H4z'],
  terminal: ['M4 5h16v14H4z', 'm8 10 3 2-3 2', 'M13 15h3'],
  diff: ['M8 4v10', 'M3 9h10', 'M14 19h7', 'M17 4l-6 16'],
  home: ['M4 11 12 4l8 7', 'M6 9.5V20h12V9.5'],
  dashboard: ['M4 4h7v9H4z', 'M13 4h7v5h-7z', 'M13 11h7v9h-7z', 'M4 15h7v5H4z'],
  components: ['M12 3 3 8l9 5 9-5-9-5Z', 'm3 13 9 5 9-5', 'm3 17.5 9 5 9-5'],
  list: ['M4 6h16', 'M4 12h16', 'M4 18h10'],
  stats: ['M4 20h16', 'M7 16v-5', 'M12 16V6', 'M17 16v-8'],
  settings: ['M4 7h10', 'M18 7h2', 'M4 17h4', 'M12 17h8', 'M16 5v4', 'M10 15v4'],
  upload: ['M12 15V4', 'm7 9 5-5 5 5', 'M5 15v4a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1v-4'],
  signout: ['M15 4h4a1 1 0 0 1 1 1v14a1 1 0 0 1-1 1h-4', 'M10 16l-4-4 4-4', 'M6 12h10'],
  search: ['M10.5 17a6.5 6.5 0 1 0 0-13 6.5 6.5 0 0 0 0 13Z', 'm20 20-4.5-4.5'],
  more: ['M5 12h.01', 'M12 12h.01', 'M19 12h.01'],
  info: ['M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18Z', 'M12 11v5', 'M12 8h.01'],
  alert: [
    'M10.3 4.2 2.6 17.5A2 2 0 0 0 4.3 20.5h15.4a2 2 0 0 0 1.7-3L13.7 4.2a2 2 0 0 0-3.4 0Z',
    'M12 9.5v4',
    'M12 17h.01',
  ],
  pin: ['M9 4h6', 'M10 4v5l-3 4h10l-3-4V4', 'M12 13v7'],
  refresh: ['M20 11a8 8 0 1 0-2.3 5.7', 'M20 4v7h-7'],
  pulse: ['M3 12h4l3-7 4 14 3-7h4'],
  trash: ['M4 7h16', 'M10 11v6', 'M14 11v6', 'M6 7l1 13h10l1-13', 'M9 7V4h6v3'],
  close: ['M6 6l12 12', 'M18 6 6 18'],
  link: [
    'M10 14a4 4 0 0 0 5.7 0l3-3a4 4 0 0 0-5.7-5.7l-1 1',
    'M14 10a4 4 0 0 0-5.7 0l-3 3a4 4 0 0 0 5.7 5.7l1-1',
  ],
  lock: ['M6 11h12v9H6z', 'M8.5 11V8a3.5 3.5 0 0 1 7 0v3'],
  box: ['M4 8l8-4 8 4v8l-8 4-8-4Z', 'M4 8l8 4 8-4', 'M12 12v8'],
  moon: ['M20 14.5A8 8 0 0 1 9.5 4a8 8 0 1 0 10.5 10.5Z'],
} as const;

export type IconName = keyof typeof PATHS;

/** A decorative icon: hidden from assistive technology, which reads the label beside it. */
export function Icon({ name, size = 16 }: { name: IconName; size?: number }) {
  return (
    <svg
      className="icon"
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={name === 'more' ? 3.5 : 2}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      focusable="false"
    >
      {PATHS[name].map((d) => (
        <path key={d} d={d} />
      ))}
    </svg>
  );
}

/** Outpost's mark: a flag on a ridge, cut out of a disc in the brand colour. */
export function Mark({ size = 32 }: { size?: number }) {
  return (
    <svg className="mark" width={size} height={size} viewBox="0 0 32 32" aria-hidden="true">
      <circle cx="16" cy="16" r="16" fill="var(--brand)" />
      <path
        d="M7 23h18M12 23V9l8 3-8 3"
        fill="none"
        stroke="var(--card)"
        strokeWidth="1.8"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
    </svg>
  );
}
