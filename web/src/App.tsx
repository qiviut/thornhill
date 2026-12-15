import { useCallback, useEffect, useRef, useState } from "react";
import { ControlLink, type BusEvent } from "./ws";
import { disposePrebaked, earcons, playPrebaked, prefetchPrebaked, unlockAudio } from "./earcons";
import {
  type Job,
  parseJobSnapshot,
  type SessionState,
  upsertJobHistory,
} from "./protocol";
import {
  getPushStatus,
  type PushStatus,
  pushStatusLabel,
  subscribePush,
  unsubscribePush,
} from "./push";
import { waitForIce, waitForRemoteAudioDrain } from "./voice-call";
import { Icon, Wordmark } from "./Icon";
import { JobBoard } from "./JobBoard";
import { Transcript, type TranscriptLine } from "./Transcript";
import { Diagnostics } from "./Diagnostics";

const PREBAKE_KEYS = ["voice_lost", "voice_down", "backend_error", "resume_ok", "approval_needed", "budget_tripped"];

export default function App() {
  const [session, setSession] = useState<SessionState>("PARKED");
  const [parkReason, setParkReason] = useState("");
  const [linkUp, setLinkUp] = useState(false);
  const [muted, setMuted] = useState(false);
  const [connecting, setConnecting] = useState(false);
  const connectingRef = useRef(false);
  const [jobs, setJobs] = useState<Map<string, Job>>(new Map());
  const [ticker, setTicker] = useState<TranscriptLine[]>([]);
  const [notice, setNotice] = useState("");
  const [pushStatus, setPushStatus] = useState<PushStatus>("checking");
  const [pushBusy, setPushBusy] = useState(false);

  const pcRef = useRef<RTCPeerConnection | null>(null);
  const micRef = useRef<MediaStream | null>(null);
  const audioRef = useRef<HTMLAudioElement | null>(null);
  const connectAbortRef = useRef<AbortController | null>(null);
  const drainAbortRef = useRef<AbortController | null>(null);
  const rolloverTimerRef = useRef<number | null>(null);
  const callGenerationRef = useRef(0);
  const linkRef = useRef<ControlLink | null>(null);
  const mutedRef = useRef(false);
  const sessionRef = useRef<SessionState>("PARKED");
  sessionRef.current = session;
  mutedRef.current = muted;

  const pushState = useCallback(() => {
    linkRef.current?.sendState(mutedRef.current, document.hidden);
  }, []);

  const cancelParkWork = useCallback(() => {
    drainAbortRef.current?.abort();
    drainAbortRef.current = null;
    if (rolloverTimerRef.current !== null) {
      window.clearTimeout(rolloverTimerRef.current);
      rolloverTimerRef.current = null;
    }
  }, []);

  const teardownCall = useCallback(() => {
    cancelParkWork();
    callGenerationRef.current += 1;
    connectAbortRef.current?.abort();
    connectAbortRef.current = null;
    connectingRef.current = false;
    setConnecting(false);
    pcRef.current?.close();
    pcRef.current = null;
    micRef.current?.getTracks().forEach((track) => {
      track.stop();
    });
    micRef.current = null;
    if (audioRef.current) audioRef.current.srcObject = null;
  }, [cancelParkWork]);

  const connect = useCallback(async () => {
    if (pcRef.current || connectingRef.current) return;
    cancelParkWork();
    const generation = callGenerationRef.current + 1;
    callGenerationRef.current = generation;
    const controller = new AbortController();
    connectAbortRef.current = controller;
    const ownsCall = () => callGenerationRef.current === generation && !controller.signal.aborted;
    connectingRef.current = true;
    setConnecting(true);
    setNotice("");
    try {
      if (!window.isSecureContext || !navigator.mediaDevices?.getUserMedia) {
        throw new Error("Open Thornhill over HTTPS or localhost in a browser with microphone support.");
      }
      unlockAudio();
      prefetchPrebaked(PREBAKE_KEYS);
      const mic = await navigator.mediaDevices.getUserMedia({ audio: true });
      if (!ownsCall()) {
        mic.getTracks().forEach((track) => {
          track.stop();
        });
        return;
      }
      micRef.current = mic;
      const pc = new RTCPeerConnection();
      pcRef.current = pc;
      for (const track of mic.getTracks()) {
        track.enabled = !mutedRef.current;
        pc.addTrack(track, mic);
      }
      pc.ontrack = (ev) => {
        if (ownsCall() && pcRef.current === pc && audioRef.current) audioRef.current.srcObject = ev.streams[0];
      };
      pc.onconnectionstatechange = () => {
        if (!ownsCall() || pcRef.current !== pc) return;
        console.debug("rtc state", pc.connectionState);
        if (pc.connectionState === "failed") {
          earcons.linkLost();
          setNotice("Voice connection lost. Resume to reconnect.");
          sessionRef.current = "PARKED";
          setSession("PARKED");
          teardownCall();
        }
      };

      const offer = await pc.createOffer();
      if (!ownsCall()) return;
      await pc.setLocalDescription(offer);
      if (!ownsCall()) return;
      await waitForIce(pc, 1500, controller.signal);
      if (!ownsCall()) return;

      const resp = await fetch("/offer", {
        method: "POST",
        headers: { "Content-Type": "application/sdp" },
        body: pc.localDescription?.sdp ?? offer.sdp ?? "",
        signal: AbortSignal.any([controller.signal, AbortSignal.timeout(15_000)]),
      });
      if (!resp.ok) {
        throw new Error(`offer relay: http ${resp.status}`);
      }
      const answer = await resp.text();
      if (!ownsCall()) return;
      await pc.setRemoteDescription({ type: "answer", sdp: answer });
      if (!ownsCall() || pcRef.current !== pc) return;
      pushState();
      console.debug("call up");
    } catch (err) {
      if (callGenerationRef.current !== generation) return;
      console.warn("connect failed", err);
      setNotice(err instanceof DOMException && err.name === "NotAllowedError"
        ? "Microphone blocked. Allow microphone access in browser settings, then resume voice."
        : err instanceof Error ? err.message : "Could not start voice. Check your connection and try again.");
      teardownCall();
      void playPrebaked("voice_down");
    } finally {
      if (callGenerationRef.current === generation) {
        connectAbortRef.current = null;
        connectingRef.current = false;
        setConnecting(false);
      }
    }
  }, [cancelParkWork, pushState, teardownCall]);

  const finishPark = useCallback(async (reason: string) => {
    cancelParkWork();
    const parkedPC = pcRef.current;
    const generation = callGenerationRef.current;
    const drainController = new AbortController();
    drainAbortRef.current = drainController;
    if (parkedPC) {
      await waitForRemoteAudioDrain(parkedPC, 2500, 300, drainController.signal);
      // A replacement call or newer server state must never be torn down by a
      // stale park completion.
      if (
        drainController.signal.aborted ||
        callGenerationRef.current !== generation ||
        pcRef.current !== parkedPC ||
        sessionRef.current !== "PARKING"
      ) {
        return;
      }
    }
    if (drainController.signal.aborted || callGenerationRef.current !== generation || sessionRef.current !== "PARKING") return;
    drainAbortRef.current = null;
    sessionRef.current = "PARKED";
    setSession("PARKED");
    setParkReason(reason);
    teardownCall();
    // Replayed rollovers on a newly opened page must never start the mic.
    if (parkedPC && reason === "rollover") {
      // Invisible re-materialization: same browser permission, new call.
      const rolloverGeneration = callGenerationRef.current;
      rolloverTimerRef.current = window.setTimeout(() => {
        rolloverTimerRef.current = null;
        if (callGenerationRef.current === rolloverGeneration && sessionRef.current === "PARKED") void connect();
      }, 250);
    }
  }, [cancelParkWork, connect, teardownCall]);

  const handleEvent = useCallback(
    (e: BusEvent) => {
      switch (e.kind) {
        case "session.state": {
          const { state: st, reason } = e.payload;
          if (st === "PARKED") {
            // The server has stopped producing audio, but RTP already in flight
            // can still be audible in the browser. Keep the visible drain state
            // and peer connection until the receiver reports a quiet window.
            sessionRef.current = "PARKING";
            setSession("PARKING");
            setParkReason(reason || "finishing current audio");
            void finishPark(reason);
            break;
          }
          cancelParkWork();
          sessionRef.current = st;
          setSession(st);
          setParkReason(reason);
          if (st === "PARKING") {
            // Server-originated park requests (including the voice tool) must
            // stop new input just like the Park button while remote audio drains.
            micRef.current?.getAudioTracks().forEach((track) => {
              track.enabled = false;
            });
          }
          break;
        }
        case "transcript.user":
          setTicker((t) => clip(t, { who: "you", text: e.payload.text, ts: e.ts }));
          break;
        case "transcript.assistant":
          setTicker((t) => clip(t, { who: "desk", text: e.payload.text, ts: e.ts }));
          break;
        case "job.queued":
        case "job.running":
        case "job.needs_input":
        case "job.needs_approval":
        case "job.approval_parked":
        case "job.approval_resolved":
        case "job.progress":
        case "job.done":
        case "job.failed":
        case "job.cancelled": {
          const job = parseJobSnapshot(e);
          if (!job) {
            setNotice(`Ignored a malformed ${e.kind} event.`);
            break;
          }
          // Job lifecycle events carry complete snapshots. Replace rather
          // than merge so omitted cleared fields cannot survive earlier state.
          setJobs((m) => upsertJobHistory(m, job));
          if (e.kind === "job.done") earcons.jobDone();
          if (e.kind === "job.failed") earcons.jobFail();
          if (e.kind === "job.needs_input") earcons.needsInput();
          if (e.kind === "job.needs_approval") {
            if (sessionRef.current === "PARKED") void playPrebaked("approval_needed");
            else earcons.needsInput();
          }
          break;
        }
        case "job.renamed": {
          const jobID = e.job_id;
          const { to } = e.payload;
          setJobs((m) => {
            const next = new Map(m);
            const prev = next.get(jobID);
            if (prev) next.set(jobID, { ...prev, display_name: to });
            return next;
          });
          break;
        }
        case "error.voice": {
          const msg = e.payload.message;
          setNotice(msg);
          const key = e.payload.play;
          if (key) void playPrebaked(key);
          break;
        }
        case "job.approval_auto_denied":
        case "job.approval_auto_allowed":
        case "hermes.hook":
        case "usage":
          break;
        default:
          assertNever(e);
      }
    },
    [cancelParkWork, finishPark],
  );

  useEffect(() => {
    const link = new ControlLink({
      onEvent: handleEvent,
      onLink: (up) => {
        setLinkUp(up);
        if (up) {
          earcons.linkOk();
          if (pcRef.current) pushState();
        } else earcons.linkLost();
      },
      onProtocolError: setNotice,
    });
    linkRef.current = link;
    link.start();
    const vis = () => pushState();
    document.addEventListener("visibilitychange", vis);
    return () => {
      document.removeEventListener("visibilitychange", vis);
      link.stop();
      teardownCall();
      disposePrebaked();
    };
  }, [handleEvent, pushState, teardownCall]);

  useEffect(() => {
    const controller = new AbortController();
    void getPushStatus(controller.signal)
      .then(setPushStatus)
      .catch((error: unknown) => {
        if (!controller.signal.aborted) {
          console.warn("notification status failed", error);
          setPushStatus("unavailable");
        }
      });
    return () => controller.abort();
  }, []);

  const togglePush = useCallback(async () => {
    if (pushBusy) return;
    setPushBusy(true);
    setNotice("");
    try {
      setPushStatus(pushStatus === "subscribed" ? await unsubscribePush() : await subscribePush());
    } catch (error) {
      console.warn("notification enrollment failed", error);
      setNotice("Notification enrollment failed. Durable results remain available when you resume.");
    } finally {
      setPushBusy(false);
    }
  }, [pushBusy, pushStatus]);

  const toggleMute = useCallback(() => {
    if (sessionRef.current === "PARKING" || sessionRef.current === "PARKED") return;
    const next = !mutedRef.current;
    micRef.current?.getAudioTracks().forEach((track) => {
      track.enabled = !next;
    });
    mutedRef.current = next;
    setMuted(next);
    pushState();
  }, [pushState]);

  const park = useCallback(() => {
    if (!linkRef.current?.sendPark()) {
      setNotice("Control link is down; voice session was not parked.");
      return;
    }
    // Stop sending new microphone audio while keeping the peer connection and
    // remote audio alive until the server confirms the current output drained.
    micRef.current?.getAudioTracks().forEach((track) => {
      track.enabled = false;
    });
    sessionRef.current = "PARKING";
    setSession("PARKING");
    setParkReason("finishing current audio");
  }, []);

  const sendText = useCallback((message: string) => {
    if (sessionRef.current !== "LIVE" && sessionRef.current !== "QUIET") return false;
    if (!linkRef.current?.sendText(message)) {
      setNotice("Message not sent. Check the connection or shorten your message and try again.");
      return false;
    }
    setTicker((t) => clip(t, { who: "you", text: message, ts: new Date().toISOString() }));
    return true;
  }, []);

  const active = session === "LIVE" || session === "QUIET";
  const title = connecting ? "Connecting…" : session === "PARKED" ? "Session parked" :
    session === "PARKING" ? "Finishing audio…" : muted ? "Mic muted" :
    session === "QUIET" ? "Standing by" : "Session live";
  const alertsLabel = pushBusy ? "Alerts…" : pushStatusLabel(pushStatus);

  return (
    <div className="app">
      <header>
        <Wordmark />
        <div className="tools">
          <span className={linkUp ? "status connected" : "status"} role="status" title="Gateway control link">
            {linkUp ? "Connected" : "Reconnecting"}
          </span>
          <button type="button" className="secondary alerts" onClick={() => void togglePush()}
            disabled={pushBusy || !["prompt", "subscribed"].includes(pushStatus)}
            aria-label={alertsLabel} aria-pressed={pushStatus === "subscribed"}
            title={pushStatus === "denied" ? "Enable notifications in browser settings" : alertsLabel}>
            <Icon name="bell" size={18} /><span>{alertsLabel}</span>
          </button>
          <Diagnostics linkUp={linkUp} />
        </div>
      </header>

      <main>
        <section className={`voice ${active && !muted ? "listening" : ""}`} aria-labelledby="voice-title">
          <div className="eyebrow"><Icon name="wave" size={22} />Voice desk</div>
          <h1 id="voice-title" aria-live="polite">{title}</h1>
          <div className="controls">
            {session === "PARKED" ? (
              <button type="button" className="primary" onClick={() => void connect()} disabled={connecting || !linkUp}
                title={!linkUp ? "Waiting for the control link" : undefined}>
                <Icon name={muted ? "mute" : "mic"} />{connecting ? "Connecting…" : muted ? "Resume muted" : "Resume voice"}
              </button>
            ) : (
              <>
                <button type="button" className="primary" onClick={toggleMute} disabled={!active} aria-pressed={muted}>
                  <Icon name={muted ? "mic" : "mute"} />{muted ? "Unmute" : "Mute"}
                </button>
                <button type="button" className="park" onClick={park} disabled={!active || !linkUp}>
                  <Icon name="pause" />{active ? "Park" : "Parking…"}
                </button>
              </>
            )}
          </div>
          {session === "PARKED" && parkReason && parkReason !== "explicit" &&
            <span className="reason">Parked · {parkReason.replaceAll("_", " ")}</span>}
          <span className="disclosure">AI-generated voice</span>
        </section>

        {notice && <div className="notice" role="alert">
          <span>{notice}</span>
          <button type="button" className="icon" aria-label="Dismiss notice" onClick={() => setNotice("")}><Icon name="close" /></button>
        </div>}

        <div className="workspace">
          <Transcript lines={ticker} online={linkUp} active={active} onSend={sendText} />
          <JobBoard jobs={jobs} />
        </div>
      </main>

      <footer>
        <span>© 2026 Thornhill contributors · AGPL-3.0-only · no warranty</span>
        <a href="https://github.com/qiviut/thornhill" target="_blank" rel="noreferrer">
          <Icon name="code" size={16}/> Source <Icon name="arrow" size={13}/>
        </a>
      </footer>

      {/* biome-ignore lint/a11y/useMediaCaption: live WebRTC speech has no static caption track. */}
      <audio ref={audioRef} autoPlay />
    </div>
  );
}

function clip(arr: TranscriptLine[], line: Omit<TranscriptLine, "id">): TranscriptLine[] {
  return [...arr.slice(-99), { ...line, id: crypto.randomUUID() }];
}

function assertNever(value: never): never {
  throw new Error(`unhandled control event: ${JSON.stringify(value)}`);
}
