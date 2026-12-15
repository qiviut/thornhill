import { useEffect, useState } from "react";
import { Icon } from "./Icon";
import type { Briefing } from "./protocol";

interface Props {
  briefing: Briefing;
  enabled: boolean;
  onRead: (id: string) => boolean;
}

export function BriefingCard({ briefing, enabled, onRead }: Props) {
  const [receipt, setReceipt] = useState<"idle" | "pending" | "failed">("idle");

  // Only the matching server event clears the card. A lost response allows
  // another deliberate click, never an automatic retry.
  useEffect(() => {
    if (receipt !== "pending") return;
    const timer = window.setTimeout(() => setReceipt("failed"), 8000);
    return () => window.clearTimeout(timer);
  }, [receipt]);

  return (
    <section className="briefing" aria-labelledby="briefing-title">
      <h2 id="briefing-title"><Icon name="bell" size={18} />Job briefing</h2>
      <ul aria-live="polite">
        {briefing.lines.map((line, index) => (
          // biome-ignore lint/suspicious/noArrayIndexKey: The lines are immutable within one briefing and may repeat.
          <li key={index} dir="auto">{line}</li>
        ))}
      </ul>
      <div className="receipt">
        <p role="status">{receipt === "failed" ? "Read receipt unconfirmed. Try again." : "Marking this as read leaves approvals pending."}</p>
        <button type="button" className="secondary" disabled={!enabled || receipt === "pending"}
          onClick={() => setReceipt(onRead(briefing.id) ? "pending" : "failed")}>
          {receipt === "pending" ? "Confirming…" : "Mark as read"}
        </button>
      </div>
    </section>
  );
}
