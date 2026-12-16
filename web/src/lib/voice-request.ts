// A request to start a voice call in a conversation from outside its page (#20818's web side): answering an urgent call
// opens its conversation and talks there, and a missed call's Call back talks in its conversation. The voice module's
// composer entry (modules/voice/chat/slots.tsx) takes the request when its page shows that conversation and can call;
// the core never imports the module. The click that asked has already happened: the call starts on the page's sticky
// user activation, as a browser allows after any earlier gesture.

/** Reusable context packet for launching an outbound call into a realtime duplex voice session. */
export interface OutboundCallContextPacket {
  call_id: string;
  kind?: string;
  purpose?: string;
  rule_id?: string;
  rule_text?: string;
  title: string;
  opening_line: string;
  reason?: string;
  body?: string;
  severity?: string;
  source_ref?: string;
  conversation_id?: string;
  machine_id?: string;
  interaction_id?: string;
  fallback_after_ms?: number;
}

/** Optional outbound-call metadata carried alongside a voice call request. */
export interface OutboundVoiceRequest {
  callID: string;
  contextPacket?: OutboundCallContextPacket;
  fallbackAfterMs?: number;
  onOutcome?: (outcome: "ready" | "fallback") => void;
}

/** How long a request waits for its page to show the conversation, unless it says otherwise. */
const REQUEST_MS = 20_000;

interface PendingVoiceRequest {
  mid: string;
  sid: string;
  until: number;
  outbound?: OutboundVoiceRequest;
}

let pending: PendingVoiceRequest | null = null;
const listeners = new Set<() => void>();

/** Asks for a voice call in conversation sid on computer mid (one at a time: a newer request replaces it), for `within`
 *  ms from now (a call pressed where its conversation was still to be opened asks once it is open, for longer). */
export function requestVoiceCall(mid: string, sid: string, within = REQUEST_MS, outbound?: OutboundVoiceRequest): void {
  pending = { mid, sid, until: Date.now() + within, outbound };
  listeners.forEach((l) => l());
}

/** The request for this conversation, taken (true once): false when there is none, or it is too old. */
export function takeVoiceCall(mid: string, sid: string): boolean {
  return takeVoiceCallRequest(mid, sid) !== null;
}

/** Takes the pending request for this conversation along with any outbound call metadata. */
export function takeVoiceCallRequest(mid: string, sid: string): { outbound?: OutboundVoiceRequest } | null {
  const p = pending;
  if (!p || p.mid !== mid || p.sid !== sid) return null;
  pending = null;
  if (Date.now() > p.until) return null;
  return { outbound: p.outbound };
}

/** Tells l of each new request; returns the stop. */
export function onVoiceRequest(l: () => void): () => void {
  listeners.add(l);
  return () => void listeners.delete(l);
}
