const paths = {
  mic: "M9 5a3 3 0 0 1 6 0v7a3 3 0 1 1-6 0zM5 10v2a7 7 0 1 0 14 0v-2m-7 9v3m-3 0h6",
  mute: "M2 2l20 20M9 5a3 3 0 0 1 6 0v6M9 9v3a3 3 0 0 0 5 2m-9-4v2a7 7 0 0 0 12 5m2-4v-3m-7 9v3m-3 0h6",
  pause: "M8 5v14m8-14v14",
  sliders: "M3 7h3m4 0h11M3 17h11m4 0h3M10 7a2 2 0 1 1-4 0 2 2 0 1 1 4 0m8 10a2 2 0 1 1-4 0 2 2 0 1 1 4 0",
  bell: "M4 17h16l-2-4V9a6 6 0 0 0-12 0v4zM10 20q2 3 4 0",
  wave: "M2 10v4m4-8v12m4-16v20m4-14v8m4-11v14m4-9v4",
  chat: "M6 4h12a3 3 0 0 1 3 3v8a3 3 0 0 1-3 3H9l-6 4V7a3 3 0 0 1 3-3zM7 9h10M7 13h6",
  layers: "M2 7l10-5 10 5-10 5zM2 12l10 5 10-5M2 17l10 5 10-5",
  search: "M17 10a7 7 0 1 1-14 0 7 7 0 1 1 14 0m-2 5 6 6",
  close: "M6 6l12 12M6 18 18 6",
  send: "M12 20V4m-7 7 7-7 7 7",
  expand: "M4 9V4h5m6 0h5v5M4 15v5h5m6 0h5v-5",
  collapse: "M4 9h5V4m6 0v5h5M4 15h5v5m6 0v-5h5",
  arrow: "M5 19 19 5M6 5h13v13",
  code: "M8 6l-6 6 6 6m8-12 6 6-6 6M14 4l-4 16",
  down: "M5 10l7 7 7-7",
};

export function Icon({ name, size = 20 }: { name: keyof typeof paths; size?: number }) {
  return (
    <svg aria-hidden="true" width={size} height={size} viewBox="0 0 24 24" fill="none"
      stroke="currentColor" strokeWidth="1.85" strokeLinecap="round" strokeLinejoin="round">
      <path d={paths[name]} />
    </svg>
  );
}

export function Wordmark() {
  return (
    <div className="brand">
      <svg aria-hidden="true" width="44" height="36" viewBox="0 0 44 36">
        <circle cx="30" cy="10" r="8" fill="#f57b38" />
        <path d="M1 31 16 6l10 16 5-8 12 17H31L16 11 8 31Zm11 0 5-13 9 13Z" fill="currentColor"/>
      </svg>
      Thornhill
    </div>
  );
}
