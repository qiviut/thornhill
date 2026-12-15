/** Live negotiates an event channel alongside audio. The gateway restricts
 * both directions. The desk's only browser control path is /ws. */
export async function negotiateVoice(pc: RTCPeerConnection, signal: AbortSignal): Promise<string> {
  pc.createDataChannel("oai-events");
  const offer = await pc.createOffer();
  signal.throwIfAborted();
  await pc.setLocalDescription(offer);
  await waitForIce(pc, 1500, signal);
  signal.throwIfAborted();

  const sdp = pc.localDescription?.sdp ?? offer.sdp;
  if (!sdp) throw new Error("This browser could not prepare a voice connection.");
  const response = await fetch("/offer", {
    method: "POST",
    headers: { "Content-Type": "application/sdp" },
    body: sdp,
    signal,
    redirect: "error",
  });
  if (response.status === 429) throw new Error("Daily voice budget reached.");
  if (!response.ok) throw new Error(`Voice unavailable (HTTP ${response.status}). Resume to try again.`);
  const deskID = response.headers.get("X-Thornhill-Desk-ID");
  if (!deskID?.trim()) throw new Error("The gateway did not identify this desk. Reload Thornhill to try again.");
  const answer = await response.text();
  signal.throwIfAborted();
  await pc.setRemoteDescription({ type: "answer", sdp: answer });
  return deskID;
}

export function waitForIce(pc: RTCPeerConnection, timeoutMs: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted || pc.iceGatheringState === "complete") return Promise.resolve();
  return new Promise((resolve) => {
    const finish = () => {
      globalThis.clearTimeout(timer);
      pc.removeEventListener("icegatheringstatechange", onChange);
      signal.removeEventListener("abort", finish);
      resolve();
    };
    const onChange = () => {
      if (pc.iceGatheringState === "complete") finish();
    };
    const timer = globalThis.setTimeout(finish, timeoutMs);
    pc.addEventListener("icegatheringstatechange", onChange);
    signal.addEventListener("abort", finish, { once: true });
  });
}

export async function waitForRemoteAudioDrain(
  pc: RTCPeerConnection,
  maxWaitMs: number,
  quietWindowMs: number,
  signal: AbortSignal,
): Promise<void> {
  const started = performance.now();
  let quietSince = started;
  while (!signal.aborted && performance.now() - started < maxWaitMs) {
    if (pc.connectionState === "closed" || pc.connectionState === "failed") return;
    const now = performance.now();
    let level = 0;
    for (const receiver of pc.getReceivers()) {
      if (receiver.track?.kind !== "audio" || !receiver.getSynchronizationSources) continue;
      for (const source of receiver.getSynchronizationSources()) {
        // Ignore stale RTP observations. A stream that has stopped sending is
        // quiet once its last packet has aged out of the receiver window.
        if (now - source.timestamp <= 500) level = Math.max(level, source.audioLevel ?? 0);
      }
    }
    if (level <= 0.01) {
      if (now - quietSince >= quietWindowMs) return;
    } else {
      quietSince = now;
    }
    await abortableDelay(50, signal);
  }
}

export function abortableDelay(delayMs: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.resolve();
  return new Promise((resolve) => {
    const finish = () => {
      globalThis.clearTimeout(timer);
      signal.removeEventListener("abort", finish);
      resolve();
    };
    const timer = globalThis.setTimeout(finish, delayMs);
    signal.addEventListener("abort", finish, { once: true });
  });
}
