import { useCallback, useEffect, useRef, useState } from "react";
import { ControlLink, type BusEvent } from "./ws";
import { disposePrebaked, earcons, playPrebaked, prefetchPrebaked, unlockAudio } from "./earcons";
import {
  type Briefing,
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
import { negotiateVoice, waitForRemoteAudioDrain } from "./voice-call";
import { Icon, Wordmark } from "./Icon";
import { BriefingCard } from "./BriefingCard";
import { jobStatus } from "./board";
import { JobBoard } from "./JobBoard";
import { Transcript, type TranscriptLine } from "./Transcript";
import { Diagnostics } from "./Diagnostics";

const PREBAKE_KEYS = ["voice_lost", "voice_down", "backend_error", "resume_ok", "approval_needed", "budget_tripped"];

interface LocalCall {
  controller: AbortController;
  previousDesk: string;
  id: string;
  ready: boolean;
}

export default function App() {
  const [session, setSession] = useState<SessionState>("PARKED");
  const [deskID, setDeskID] = useState("");
  const [parkReason, setParkReason] = useState("");
  const [linkUp, setLinkUp] = useState(false);
  const [muted, setMuted] = useState(false);
  const [voice, setVoice] = useState<"idle" | "connecting" | "local">("idle");
  const [interrupted, setInterrupted] = useState(false);
  const [audioBlocked, setAudioBlocked] = useState(false);
  const [briefing, setBriefing] = useState<Briefing | null>(null);
  const [jobs, setJobs] = useState<Map<string, Job>>(new Map());
  const [ticker, setTicker] = useState<TranscriptLine[]>([]);
  const [notice, setNotice] = useState("");
  const [pushStatus, setPushStatus] = useState<PushStatus>("checking");
  const [pushBusy, setPushBusy] = useState(false);

  const pcRef = useRef<RTCPeerConnection | null>(null);
  const micRef = useRef<MediaStream | null>(null);
  const audioRef = useRef<HTMLAudioElement | null>(null);
  const localCall = useRef<LocalCall | null>(null);
  const currentDesk = useRef("");
  const drainAbortRef = useRef<AbortController | null>(null);
  const rolloverTimerRef = useRef<number | null>(null);
  const callGenerationRef = useRef(0);
  const linkRef = useRef<ControlLink | null>(null);
  const mutedRef = useRef(false);
  const sessionRef = useRef<SessionState>("PARKED");

  const pushState = useCallback(() => {
    const call = localCall.current;
    if (call?.ready && call.id === currentDesk.current) {
      linkRef.current?.sendState(call.id, mutedRef.current, document.hidden);
    }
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
    localCall.current?.controller.abort();
    localCall.current = null;
    setVoice("idle");
    setInterrupted(false);
    setAudioBlocked(false);
    pcRef.current?.close();
    pcRef.current = null;
    micRef.current?.getTracks().forEach((track) => {
      track.stop();
    });
    micRef.current = null;
    if (audioRef.current) {
      audioRef.current.pause();
      audioRef.current.srcObject = null;
    }
  }, [cancelParkWork]);

  const stopLocal = useCallback((message: string) => {
    teardownCall();
    setNotice(message);
  }, [teardownCall]);

  // The SDP answer and the gateway's LIVE event can arrive in either order.
  // Only enable this microphone when both identify the same desk. A handoff
  // closes the old peer without parking the replacement on the other device.
  const syncVoice = useCallback(() => {
    const call = localCall.current;
    if (!call?.id) return;
    if (call.id !== currentDesk.current) {
      if (call.ready || call.previousDesk !== currentDesk.current) teardownCall();
      return;
    }
    if (call.ready || sessionRef.current === "PARKING" || sessionRef.current === "PARKED") return;
    call.ready = true;
    micRef.current?.getAudioTracks().forEach((track) => {
      track.enabled = !mutedRef.current;
    });
    setVoice("local");
    pushState();
  }, [pushState, teardownCall]);

  const playVoice = useCallback(async () => {
    const audio = audioRef.current;
    const stream = audio?.srcObject;
    if (!audio || !stream) return;
    try {
      await audio.play();
      if (audio.srcObject === stream) setAudioBlocked(false);
    } catch {
      // Mobile autoplay policy can require a second, explicit gesture.
      if (audio.srcObject === stream && audio.paused) setAudioBlocked(true);
    }
  }, []);

  const connect = useCallback(async () => {
    if (localCall.current || sessionRef.current === "PARKING" || !linkRef.current?.connected) return;
    cancelParkWork();
    const generation = callGenerationRef.current + 1;
    callGenerationRef.current = generation;
    const controller = new AbortController();
    const call: LocalCall = { controller, previousDesk: currentDesk.current, id: "", ready: false };
    localCall.current = call;
    const ownsCall = () => callGenerationRef.current === generation && !controller.signal.aborted;
    setVoice("connecting");
    setNotice("");
    setParkReason("");
    // Permission prompts can remain unanswered, and a valid SDP answer alone
    // does not mean the gateway's desk is ready to accept input.
    const timeout = window.setTimeout(() => {
      if (ownsCall() && !call.ready) {
        stopLocal("Voice setup timed out. Check microphone access and resume to try again.");
      }
    }, 45_000);
    controller.signal.addEventListener("abort", () => window.clearTimeout(timeout), { once: true });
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
      if (!linkRef.current?.connected) throw new Error("Wait for the control link to reconnect, then resume voice.");
      const pc = new RTCPeerConnection();
      pcRef.current = pc;
      for (const track of mic.getAudioTracks()) {
        track.enabled = false;
        track.onended = () => {
          if (ownsCall()) stopLocal("Microphone disconnected. Check your input device, then resume voice.");
        };
        pc.addTrack(track, mic);
      }
      pc.ontrack = (ev) => {
        if (!ownsCall() || ev.track.kind !== "audio" || !audioRef.current) return;
        audioRef.current.srcObject = ev.streams[0] ?? new MediaStream([ev.track]);
        void playVoice();
      };
      pc.onconnectionstatechange = () => {
        if (!ownsCall() || pcRef.current !== pc) return;
        setInterrupted(pc.connectionState === "disconnected");
        if (pc.connectionState === "failed" || pc.connectionState === "closed") {
          earcons.linkLost();
          stopLocal("Voice connection lost. Resume to reconnect.");
        }
      };
      call.id = await negotiateVoice(pc, controller.signal);
      if (!ownsCall()) return;
      syncVoice();
    } catch (err) {
      if (!ownsCall()) return;
      stopLocal(err instanceof DOMException && err.name === "NotAllowedError"
        ? "Microphone blocked. Allow microphone access in browser settings, then resume voice."
        : err instanceof Error && err.name === "Error" ? err.message : "Could not start voice. Check your microphone and connection, then try again.");
      void playPrebaked("voice_down");
    }
  }, [cancelParkWork, playVoice, stopLocal, syncVoice]);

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
          const { state: st, reason, desk_id: id } = e.payload;
          if (currentDesk.current !== id) setBriefing(null);
          currentDesk.current = id;
          setDeskID(id);
          sessionRef.current = st;
          syncVoice();
          if (st === "PARKING" || st === "PARKED") {
            // Stop the mic immediately, even when the intermediate PARKING
            // event was missed during a control-link outage.
            micRef.current?.getAudioTracks().forEach((track) => {
              track.enabled = false;
            });
          }
          if (st === "PARKED") {
            setBriefing(null);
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
          setSession(st);
          setParkReason(reason);
          break;
        }
        case "briefing.pending":
          setBriefing(e.payload);
          break;
        case "briefing.acknowledged":
          setBriefing((current) => current?.id === e.payload.id ? null : current);
          break;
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
    [cancelParkWork, finishPark, syncVoice],
  );

  useEffect(() => {
    const link = new ControlLink({
      onEvent: handleEvent,
      onLink: (up) => {
        setLinkUp(up);
        if (up) {
          earcons.linkOk();
          pushState();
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
    if (!localCall.current?.ready) return;
    if (sessionRef.current === "PARKING" || sessionRef.current === "PARKED") return;
    if (mutedRef.current && !linkRef.current?.connected) return;
    const next = !mutedRef.current;
    micRef.current?.getAudioTracks().forEach((track) => {
      track.enabled = !next;
    });
    mutedRef.current = next;
    setMuted(next);
    pushState();
  }, [pushState]);

  const park = useCallback(() => {
    if (currentDesk.current !== deskID) return;
    if (sessionRef.current !== "LIVE" && sessionRef.current !== "QUIET") return;
    if (!linkRef.current?.sendPark(deskID)) {
      setNotice("Control link is down. The desk could not confirm parking.");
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
  }, [deskID]);

  const sendText = useCallback((message: string) => {
    if (currentDesk.current !== deskID) return false;
    if (sessionRef.current !== "LIVE" && sessionRef.current !== "QUIET") return false;
    if (!linkRef.current?.sendText(deskID, message)) {
      setNotice("Message not sent. Check the connection or shorten your message and try again.");
      return false;
    }
    setTicker((t) => clip(t, { who: "you", text: message, ts: new Date().toISOString() }));
    return true;
  }, [deskID]);

  const connecting = voice === "connecting";
  const active = !connecting && (session === "LIVE" || session === "QUIET");
  const elsewhere = active && voice === "idle";
  const attention = Array.from(jobs.values()).filter((job) => jobStatus(job).filter === "Attention").length;
  const title = connecting ? "Connecting…" : session === "PARKED" ? "Session parked" :
    session === "PARKING" ? "Finishing audio…" : elsewhere ? "Live elsewhere" : muted ? "Mic muted" :
    interrupted ? "Voice interrupted" : session === "QUIET" ? "Standing by" : "Session live";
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
        <section id="voice" className={`voice ${voice === "local" && active && !muted && !interrupted ? "listening" : ""}`} aria-labelledby="voice-title">
          <div className="eyebrow"><Icon name="wave" size={22} />Voice desk</div>
          <h1 id="voice-title" aria-live="polite">{title}</h1>
          <div className="controls">
            {connecting ? (
              <button type="button" className="park" onClick={() => stopLocal("")}>
                <Icon name="close" />Cancel
              </button>
            ) : session === "PARKED" ? (
              <button type="button" className="primary" onClick={() => void connect()} disabled={!linkUp}
                title={!linkUp ? "Waiting for the control link" : undefined}>
                <Icon name={muted ? "mute" : "mic"} />{muted ? "Resume muted" : "Resume voice"}
              </button>
            ) : (
              <>
                {elsewhere ? (
                  <button type="button" className="primary" onClick={() => void connect()} disabled={!linkUp}>
                    <Icon name={muted ? "mute" : "mic"} />Move voice here
                  </button>
                ) : (
                  <button type="button" className="primary" onClick={toggleMute} disabled={!active || (muted && !linkUp)} aria-pressed={muted}>
                    <Icon name={muted ? "mic" : "mute"} />{muted ? "Unmute" : "Mute"}
                  </button>
                )}
                {linkUp || voice === "idle" ? (
                  <button type="button" className="park" onClick={park} disabled={!active || !linkUp}>
                    <Icon name="pause" />{active ? "Park" : "Parking…"}
                  </button>
                ) : (
                  <button type="button" className="park"
                    onClick={() => stopLocal("Voice stopped on this device. The desk could not confirm parking.")}>
                    <Icon name="close" />Stop here
                  </button>
                )}
              </>
            )}
          </div>
          {session === "PARKED" && parkReason && parkReason !== "explicit" &&
            <span className="reason">Parked · {parkReason.replaceAll("_", " ")}</span>}
          <span className="disclosure">AI-generated voice</span>
        </section>

        <nav className="shortcuts" aria-label="Desk sections">
          <a href="#voice"><Icon name={muted ? "mute" : "mic"} size={17} />Voice</a>
          <a href="#transcript"><Icon name="chat" size={17} />Transcript</a>
          <a href="#jobs" aria-label={attention > 0 ? `Jobs, ${attention} need attention` : undefined}>
            <Icon name="layers" size={17} />Jobs
            {attention > 0 && <span className="count">{attention}</span>}
          </a>
        </nav>
        {!linkUp && active && !elsewhere && (
          <div className="notice" role="status">Control link lost. You can mute or stop voice on this device while it reconnects.</div>
        )}
        {audioBlocked && <div className="notice" role="alert">
          <span>Voice playback paused. Check browser sound permissions.</span>
          <button type="button" className="secondary" onClick={() => void playVoice()}>Enable audio</button>
        </div>}
        {notice && <div className="notice" role="alert">
          <span>{notice}</span>
          <button type="button" className="icon" aria-label="Dismiss notice" onClick={() => setNotice("")}><Icon name="close" /></button>
        </div>}

        {briefing && <BriefingCard key={briefing.id} briefing={briefing} enabled={active && linkUp}
          onRead={(id) => linkRef.current?.acknowledgeBriefing(deskID, id) ?? false} />}

        <div className="workspace">
          <Transcript lines={ticker} online={linkUp} active={active} onSend={sendText} />
          <JobBoard jobs={jobs} attention={attention} />
        </div>
      </main>

      <footer>
        <span>© 2026 Thornhill contributors · AGPL-3.0-only · no warranty</span>
        <a href="https://github.com/qiviut/thornhill" target="_blank" rel="noreferrer">
          <Icon name="code" size={16}/> Source <Icon name="arrow" size={13}/>
        </a>
      </footer>

      {/* biome-ignore lint/a11y/useMediaCaption: live WebRTC speech has no static caption track. */}
      <audio ref={audioRef} autoPlay playsInline onPlaying={() => setAudioBlocked(false)}
        onPause={(event) => {
          if (event.currentTarget.srcObject && event.currentTarget.paused) setAudioBlocked(true);
        }} />
    </div>
  );
}

function clip(arr: TranscriptLine[], line: Omit<TranscriptLine, "id">): TranscriptLine[] {
  return [...arr.slice(-99), { ...line, id: crypto.randomUUID() }];
}

function assertNever(value: never): never {
  throw new Error(`unhandled control event: ${JSON.stringify(value)}`);
}
