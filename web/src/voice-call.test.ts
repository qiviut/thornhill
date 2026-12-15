import { afterEach, describe, expect, it, vi } from "vitest";
import { abortableDelay, negotiateVoice, waitForIce, waitForRemoteAudioDrain } from "./voice-call";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function fakeVoicePeer() {
  const channel = { send: vi.fn() };
  const calls = {
    iceGatheringState: "complete",
    createDataChannel: vi.fn(() => channel),
    createOffer: vi.fn(async () => ({ type: "offer", sdp: "early offer" })),
    localDescription: { type: "offer", sdp: "gathered offer" },
    setLocalDescription: vi.fn(),
    setRemoteDescription: vi.fn(),
  };
  return { calls, channel, pc: calls as unknown as RTCPeerConnection };
}

describe("voice call lifecycle helpers", () => {
  it("negotiates the passive Live data channel before the SDP offer", async () => {
    const { pc, calls, channel } = fakeVoicePeer();
    const relay = vi.fn(async () => new Response("answer", { headers: { "X-Thornhill-Desk-ID": "d1" } }));
    vi.stubGlobal("fetch", relay);
    const { signal } = new AbortController();
    await expect(negotiateVoice(pc, signal)).resolves.toBe("d1");
    expect(calls.createDataChannel).toHaveBeenCalledWith("oai-events");
    expect(calls.createDataChannel).toHaveBeenCalledBefore(calls.createOffer);
    expect(channel.send).not.toHaveBeenCalled();
    expect(relay).toHaveBeenCalledWith("/offer", {
      method: "POST", headers: { "Content-Type": "application/sdp" }, body: "gathered offer", signal, redirect: "error",
    });
    expect(calls.setRemoteDescription).toHaveBeenCalledWith({ type: "answer", sdp: "answer" });
  });

  it("never applies a late answer to a cancelled call", async () => {
    const { pc, calls } = fakeVoicePeer();
    const controller = new AbortController();
    vi.stubGlobal("fetch", async () => {
      controller.abort();
      return new Response("answer", { headers: { "X-Thornhill-Desk-ID": "d1" } });
    });
    await expect(negotiateVoice(pc, controller.signal)).rejects.toMatchObject({ name: "AbortError" });
    expect(calls.setRemoteDescription).not.toHaveBeenCalled();
  });

  it("requires the gateway's desk id before applying the answer", async () => {
    const { pc, calls } = fakeVoicePeer();
    vi.stubGlobal("fetch", async () => new Response("answer"));
    await expect(negotiateVoice(pc, new AbortController().signal)).rejects.toThrow("did not identify this desk");
    expect(calls.setRemoteDescription).not.toHaveBeenCalled();
  });

  it("handles a relay failure without echoing the error response or retrying", async () => {
    const { pc, calls } = fakeVoicePeer();
    const relay = vi.fn(async () => new Response("sensitive details", { status: 502 }));
    vi.stubGlobal("fetch", relay);
    await expect(negotiateVoice(pc, new AbortController().signal))
      .rejects.toThrow("Voice unavailable (HTTP 502). Resume to try again.");
    expect(relay).toHaveBeenCalledTimes(1);
    expect(calls.setRemoteDescription).not.toHaveBeenCalled();
  });

  it("releases ICE listeners when gathering completes", async () => {
    let onChange: (() => void) | undefined;
    const pc = {
      iceGatheringState: "gathering",
      addEventListener: vi.fn((_event: string, callback: () => void) => {
        onChange = callback;
      }),
      removeEventListener: vi.fn(),
    };
    const controller = new AbortController();

    const pending = waitForIce(pc as unknown as RTCPeerConnection, 1_000, controller.signal);
    pc.iceGatheringState = "complete";
    onChange?.();
    await pending;

    expect(pc.removeEventListener).toHaveBeenCalledWith("icegatheringstatechange", onChange);
  });

  it("releases ICE listeners when call ownership is aborted", async () => {
    const pc = {
      iceGatheringState: "gathering",
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    };
    const controller = new AbortController();

    const pending = waitForIce(pc as unknown as RTCPeerConnection, 1_000, controller.signal);
    controller.abort();
    await pending;

    expect(pc.removeEventListener).toHaveBeenCalledTimes(1);
  });

  it("cancels an owned delay immediately", async () => {
    vi.useFakeTimers();
    const controller = new AbortController();
    const pending = abortableDelay(60_000, controller.signal);

    controller.abort();
    await pending;
    expect(vi.getTimerCount()).toBe(0);
  });

  it("does not wait for audio drain after a peer closes", async () => {
    const pc = {
      connectionState: "closed",
      getReceivers: vi.fn(() => []),
    };

    await expect(
      waitForRemoteAudioDrain(pc as unknown as RTCPeerConnection, 2_500, 300, new AbortController().signal),
    ).resolves.toBeUndefined();
    expect(pc.getReceivers).not.toHaveBeenCalled();
  });
});
