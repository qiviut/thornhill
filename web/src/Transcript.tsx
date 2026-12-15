import { useEffect, useRef, useState } from "react";
import { clockTime } from "./board";
import { Icon } from "./Icon";

export interface TranscriptLine {
  id: string;
  who: "you" | "desk";
  text: string;
  ts: string;
}

interface Props {
  lines: TranscriptLine[];
  active: boolean;
  online: boolean;
  onSend: (text: string) => boolean;
}

function Waveform() {
  return (
    <svg aria-hidden="true" width="172" height="64" viewBox="0 0 172 64" fill="none" strokeLinecap="round" strokeWidth="3.3">
      <defs>
        <linearGradient id="wave-ink">
          <stop stopColor="#d7dcd5"/>
          <stop offset=".18" stopColor="#91a49c"/>
          <stop offset=".4" stopColor="#3a645b"/>
          <stop offset=".55" stopColor="#477167"/>
          <stop offset=".72" stopColor="#9bafa3"/>
          <stop offset="1" stopColor="#d7dcd5"/>
        </linearGradient>
      </defs>
      <path stroke="url(#wave-ink)" d="M2 32v.1M8 31v2M14 30v4M20 28v8M26 31v2M32 25v14M38 20v24M44 26v12M50 29v6M56 23v18M62 15v34M68 8v48M74 18v28M80 24v16M86 13v38M92 20v24M98 26v12M104 18v28M110 10v44M116 22v20M122 28v8M128 25v14M134 20v24M140 25v14M146 29v6M152 27v10M158 30v4M164 31v2M170 32v.1" />
    </svg>
  );
}

export function Transcript({ lines, active, online, onSend }: Props) {
  const [text, setText] = useState("");
  const [expanded, setExpanded] = useState(false);
  const [following, setFollowing] = useState(true);
  const log = useRef<HTMLDivElement>(null);
  const latest = lines.at(-1)?.id;

  useEffect(() => {
    const el = log.current;
    if (!latest || !following || !el) return;
    const showLatest = () => { el.scrollTop = el.scrollHeight; };
    showLatest();
    const observer = new ResizeObserver(showLatest);
    observer.observe(el);
    return () => observer.disconnect();
  }, [latest, following]);

  const hint = !online ? "Waiting for the control link. Your draft will stay here." :
    !active ? "Resume voice to send your draft." : "";

  return (
    <section id="transcript" className={`panel transcript ${expanded ? "expanded" : ""}`} aria-labelledby="transcript-title">
      <div className="panel-header">
        <h2 id="transcript-title"><Icon name="chat" />Transcript</h2>
        <button type="button" className="icon" onClick={() => setExpanded(!expanded)}
          aria-expanded={expanded} aria-label={expanded ? "Collapse transcript" : "Expand transcript"}
          title={expanded ? "Collapse transcript" : "Expand transcript"}>
          <Icon name={expanded ? "collapse" : "expand"} size={18} />
        </button>
      </div>
      <div ref={log} className="lines" role="log" aria-label="Conversation transcript"
        onScroll={(e) => {
          const el = e.currentTarget;
          setFollowing(el.scrollHeight - el.scrollTop - el.clientHeight < 30);
        }}>
        {lines.length === 0 && (
          <div className="empty">
            <Waveform />
            <h3>{active ? "Session open" : "Ready when you are"}</h3>
            <p>{online ? "Your conversation will appear here." : "Waiting for the control link to reconnect."}</p>
          </div>
        )}
        {lines.map((line) => (
          <div key={line.id} className={`line ${line.who}`}>
            <strong>{line.who === "you" ? "You" : "Thornhill"}</strong>
            <time dateTime={line.ts}>{clockTime(line.ts)}</time>
            <p>{line.text}</p>
          </div>
        ))}
      </div>
      {!following && <button type="button" className="latest secondary" onClick={() => setFollowing(true)}>
        Latest <Icon name="down" size={16} />
      </button>}
      {text && hint && <span className="hint" role="status">{hint}</span>}
      <form className="composer" onSubmit={(event) => {
        event.preventDefault();
        if (!hint && text.trim() && onSend(text.trim())) {
          setText("");
          setFollowing(true);
        }
      }}>
        <input aria-label="Text message to the desk" placeholder="Type a message…" autoComplete="off" enterKeyHint="send"
          value={text} onChange={(e) => setText(e.target.value)} />
        <button type="submit" className="send" disabled={!!hint || !text.trim()} aria-label="Send message" title={hint || "Send message"}>
          <Icon name="send" />
        </button>
      </form>
    </section>
  );
}
