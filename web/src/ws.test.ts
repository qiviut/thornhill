import { describe, expect, it } from "vitest";
import { ControlLink, type ControlLinkRuntime } from "./ws";

class FakeSocket {
  readyState = 0;
  onopen: ((event: Event) => void) | null = null;
  onmessage: ((event: MessageEvent<string>) => void) | null = null;
  onclose: ((event: CloseEvent) => void) | null = null;
  onerror: ((event: Event) => void) | null = null;
  sent: string[] = [];

  open(): void {
    this.readyState = 1;
    this.onopen?.(new Event("open"));
  }

  message(data: string): void {
    this.onmessage?.({ data } as MessageEvent<string>);
  }

  close(): void {
    if (this.readyState === 3) return;
    this.readyState = 3;
    this.onclose?.(new Event("close") as CloseEvent);
  }

  send(data: string): void {
    this.sent.push(data);
  }
}

interface Timer {
  at: number;
  every: number;
  fn: () => void;
}

class FakeRuntime implements ControlLinkRuntime {
  protocol = "https:";
  host = "thornhill.test";
  sockets: FakeSocket[] = [];
  private clock = 0;
  private nextTimer = 1;
  private timers = new Map<number, Timer>();

  createSocket = (_url: string): WebSocket => {
    const socket = new FakeSocket();
    this.sockets.push(socket);
    return socket as unknown as WebSocket;
  };

  now = (): number => this.clock;

  setInterval = (fn: () => void, delay: number): number => this.addTimer(fn, delay, delay);
  clearInterval = (id: number): void => {
    this.timers.delete(id);
  };
  setTimeout = (fn: () => void, delay: number): number => this.addTimer(fn, delay, 0);
  clearTimeout = (id: number): void => {
    this.timers.delete(id);
  };

  advance(ms: number): void {
    const target = this.clock + ms;
    while (true) {
      const due = [...this.timers.entries()]
        .filter(([, timer]) => timer.at <= target)
        .sort((a, b) => a[1].at - b[1].at || a[0] - b[0])[0];
      if (!due) break;
      const [id, timer] = due;
      this.clock = timer.at;
      if (timer.every > 0) timer.at += timer.every;
      else this.timers.delete(id);
      timer.fn();
    }
    this.clock = target;
  }

  private addTimer(fn: () => void, delay: number, every: number): number {
    const id = this.nextTimer;
    this.nextTimer += 1;
    this.timers.set(id, { at: this.clock + delay, every, fn });
    return id;
  }
}

describe("ControlLink", () => {
  it("closes a half-open socket and reconnects exactly once", () => {
    const runtime = new FakeRuntime();
    const linkStates: boolean[] = [];
    const link = new ControlLink({ onEvent: () => {}, onLink: (up) => linkStates.push(up) }, runtime);

    link.start();
    expect(runtime.sockets).toHaveLength(1);
    runtime.sockets[0].open();
    expect(linkStates).toEqual([true]);
	const staleClose = runtime.sockets[0].onclose;

    runtime.advance(18_001);
    expect(runtime.sockets[0].readyState).toBe(3);
    expect(linkStates).toEqual([true, false]);
    expect(runtime.sockets).toHaveLength(2);
	staleClose?.(new Event("close") as CloseEvent);
	runtime.advance(20_000);
	expect(runtime.sockets).toHaveLength(2);
    runtime.sockets[1].open();
    expect(linkStates).toEqual([true, false, true]);
  });

  it("owns and cancels reconnect timers on stop", () => {
    const runtime = new FakeRuntime();
    const link = new ControlLink({ onEvent: () => {}, onLink: () => {} }, runtime);

    link.start();
    runtime.sockets[0].close();
    link.stop();
    runtime.advance(20_000);
    expect(runtime.sockets).toHaveLength(1);
  });

  it("skips duplicate replay across reconnects but accepts a restarted gateway", () => {
    const runtime = new FakeRuntime();
    const seen: string[] = [];
    const link = new ControlLink({ onEvent: (e) => seen.push(e.ts), onLink: () => {} }, runtime);
    const frame = (ts: string) => JSON.stringify({
      type: "event", event: { seq: 1, ts, kind: "session.state", payload: { state: "PARKED" } },
    });
    link.start();
    runtime.sockets[0].open();
    runtime.sockets[0].message(frame("first"));
    runtime.sockets[0].close();
    runtime.advance(1000);
    runtime.sockets[1].open();
    runtime.sockets[1].message(frame("first"));
    runtime.sockets[1].message(frame("restart"));
    expect(seen).toEqual(["first", "restart"]);
    link.stop();
  });

  it("reports unsent text on closed sockets, send errors and oversized UTF-8 frames", () => {
    const runtime = new FakeRuntime();
    const link = new ControlLink({ onEvent: () => {}, onLink: () => {} }, runtime);
    link.start();
    const socket = runtime.sockets[0];
    expect(link.sendText("d1", "before open")).toBe(false);
    socket.open();
    expect(link.sendText("d1", "é".repeat(16384))).toBe(false);
    expect(link.sendText("d1", "draft")).toBe(true);
    expect(socket.sent).toEqual([JSON.stringify({ type: "text", text: "draft", desk_id: "d1" })]);
    socket.send = () => { throw new Error("closed"); };
    expect(link.sendText("d1", "draft")).toBe(false);
    link.stop();
  });

  it("binds automatic microphone updates and manual park to the intended desk", () => {
    const runtime = new FakeRuntime();
    const link = new ControlLink({ onEvent: () => {}, onLink: () => {} }, runtime);
    link.start();
    const socket = runtime.sockets[0];
    socket.open();
    expect(link.sendState("", true, false)).toBe(false);
    expect(link.sendPark("")).toBe(false);
    expect(link.sendState("d1", true, false)).toBe(true);
    expect(link.sendPark("d2")).toBe(true);
    expect(socket.sent).toEqual([
      JSON.stringify({ type: "state", muted: true, hidden: false, desk_id: "d1" }),
      JSON.stringify({ type: "park", desk_id: "d2" }),
    ]);
    link.stop();
  });

  it("deduplicates a full replay including pinned session and briefing events", () => {
    const runtime = new FakeRuntime();
    const seen: number[] = [];
    const link = new ControlLink({ onEvent: (e) => seen.push(e.seq), onLink: () => {} }, runtime);
    const replay = (socket: FakeSocket) => {
      socket.open();
      const event = (seq: number, kind: string, payload: unknown) =>
        socket.message(JSON.stringify({ type: "event", event: { seq, ts: "now", kind, payload } }));
      event(1, "session.state", { state: "LIVE", desk_id: "d1" });
      event(2, "briefing.pending", { id: "b1", lines: ["Review the report"] });
      for (let seq = 3; seq <= 258; seq++) event(seq, "transcript.user", { text: "hello" });
    };
    link.start();
    replay(runtime.sockets[0]);
    runtime.sockets[0].close();
    runtime.advance(1000);
    replay(runtime.sockets[1]);
    expect(seen).toHaveLength(258);
    link.stop();
  });

  it("reports malformed frames without dispatching them", () => {
    const runtime = new FakeRuntime();
    const events: string[] = [];
    const errors: string[] = [];
    const link = new ControlLink(
      {
        onEvent: (event) => events.push(event.kind),
        onLink: () => {},
        onProtocolError: (message) => errors.push(message),
      },
      runtime,
    );

    link.start();
    runtime.sockets[0].open();
    runtime.sockets[0].message('{"type":"event","event":{"kind":"job.done"}}');
    runtime.sockets[0].message(
		'{"type":"event","event":{"seq":1,"ts":"2026-07-16T00:00:00Z","kind":"job.done","job_id":"j1","payload":{"id":"j1","display_name":"One","status":"done"}}}',
    );

    expect(errors).toHaveLength(1);
    expect(events).toEqual(["job.done"]);
  });

  it("sends a read receipt only on request, never on a pending event or replay", () => {
    const runtime = new FakeRuntime();
    const link = new ControlLink({ onEvent: () => {}, onLink: () => {} }, runtime);
    link.start();
    expect(link.connected).toBe(false);
    expect(link.acknowledgeBriefing("d1", "b1")).toBe(false);
    const socket = runtime.sockets[0];
    socket.open();
    expect(link.connected).toBe(true);
    const frame = JSON.stringify({ type: "event", event: {
      kind: "briefing.pending", seq: 2, ts: "now", payload: { id: "b1", lines: ["Check reports"] },
    } });
    socket.message(frame);
    expect(link.acknowledgeBriefing("d1", " ")).toBe(false);
    expect(link.acknowledgeBriefing("d1", "é".repeat(16384))).toBe(false);
    expect(socket.sent).toEqual([]);
    expect(link.acknowledgeBriefing("d1", "b1")).toBe(true);
    expect(socket.sent).toEqual([JSON.stringify({ type: "briefing_ack", id: "b1", desk_id: "d1" })]);
    socket.close();
    runtime.advance(1000);
    runtime.sockets[1].open();
    runtime.sockets[1].message(frame);
    expect(runtime.sockets[1].sent).toEqual([]);
    link.stop();
  });
});
