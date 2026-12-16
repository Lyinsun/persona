import { createHash, randomBytes } from "node:crypto";
import {
  closeSync,
  constants,
  fstatSync,
  fsyncSync,
  lstatSync,
  openSync,
  readFileSync,
  renameSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { join } from "node:path";

// Turn failure notices live beside the conversation's history epoch and observed wakes:
// a bounded, atomic, user-private receipt file the companion reloads after a restart.
export const PROMPT_NOTICES = ".persona-prompt-notices";
export const MAX_PROMPT_NOTICES = 64;
export const MAX_PROMPT_NOTICE_BYTES = 64 * 1024;
const MAX_NOTICE_TEXT = 16 * 1024;
const MAX_ERROR_FIELD = 8 * 1024;
const MAX_ERROR_KEYS = 24;
const MAX_TS = 64;
const MAX_INPUT = 1_000_000;
const MAX_TIME = 8.64e15;

export interface PromptNoticeError {
  [key: string]: string | number | boolean | null;
}

export interface PromptNotice {
  text: string;
  ts: string;
  error?: PromptNoticeError;
}

export interface PromptNoticeReceipt {
  startedAt: number;
  textHash: string;
  notice: PromptNotice;
}

export type PromptNoticeReceipts = Map<number, PromptNoticeReceipt>;

export function promptTextDigest(text: string): string {
  return createHash("sha256").update(text).digest("hex");
}

function isObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function cleanError(value: unknown): PromptNoticeError | undefined {
  if (!isObject(value)) return undefined;
  const out: PromptNoticeError = {};
  let count = 0;
  for (const [key, raw] of Object.entries(value)) {
    if (count >= MAX_ERROR_KEYS) break;
    if (!/^[A-Za-z0-9_]{1,64}$/.test(key)) continue;
    if (typeof raw === "string") {
      out[key] = raw.slice(0, MAX_ERROR_FIELD);
    } else if (typeof raw === "boolean" || (typeof raw === "number" && Number.isFinite(raw)) || raw === null) {
      out[key] = raw;
    } else {
      continue;
    }
    count++;
  }
  return count ? out : undefined;
}

function cleanNotice(value: unknown): PromptNotice | undefined {
  if (!isObject(value)) return undefined;
  const text = typeof value.text === "string" ? value.text.slice(0, MAX_NOTICE_TEXT) : "";
  const ts = typeof value.ts === "string" && value.ts.length > 0 && value.ts.length <= MAX_TS &&
    Number.isFinite(Date.parse(value.ts)) ? value.ts : "";
  if (!text.trim() || !ts) return undefined;
  const error = cleanError(value.error);
  return { text, ts, ...(error ? { error } : {}) };
}

function cleanReceipt(input: unknown, value: unknown): { input: number; receipt: PromptNoticeReceipt } | undefined {
  if (!isObject(value) || typeof input !== "number" || !Number.isSafeInteger(input) || input <= 0 || input > MAX_INPUT) {
    return undefined;
  }
  const startedAt = value.startedAt;
  if (typeof startedAt !== "number" || !Number.isFinite(startedAt) || startedAt < 0 || startedAt > MAX_TIME) {
    return undefined;
  }
  const textHash = typeof value.textHash === "string" && /^[0-9a-f]{64}$/.test(value.textHash) ? value.textHash : "";
  const notice = cleanNotice(value.notice);
  if (!textHash || !notice) return undefined;
  return { input, receipt: { startedAt, textHash, notice } };
}

export function parsePromptNotices(raw: string): PromptNoticeReceipts {
  const out: PromptNoticeReceipts = new Map();
  if (!raw || raw.length > MAX_PROMPT_NOTICE_BYTES) return out;
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return out;
  }
  if (!isObject(parsed) || parsed.version !== 1 || !Array.isArray(parsed.notices) || parsed.notices.length > MAX_PROMPT_NOTICES) {
    return out;
  }
  for (const entry of parsed.notices) {
    if (!isObject(entry)) continue;
    const cleaned = cleanReceipt(entry.input, entry);
    if (cleaned) out.set(cleaned.input, cleaned.receipt);
  }
  return out;
}

export function serializePromptNotices(receipts: PromptNoticeReceipts): string {
  const entries: { input: number; receipt: PromptNoticeReceipt }[] = [];
  for (const [input, receipt] of receipts) {
    const cleaned = cleanReceipt(input, receipt);
    if (cleaned) entries.push(cleaned);
  }
  entries.sort((a, b) => a.receipt.startedAt - b.receipt.startedAt || a.input - b.input);
  if (entries.length > MAX_PROMPT_NOTICES) entries.splice(0, entries.length - MAX_PROMPT_NOTICES);
  const encode = () => `${JSON.stringify({
    version: 1,
    notices: entries.map(({ input, receipt }) => ({ input, ...receipt })),
  })}\n`;
  let text = encode();
  while (entries.length > 1 && Buffer.byteLength(text) > MAX_PROMPT_NOTICE_BYTES) {
    entries.shift();
    text = encode();
  }
  if (Buffer.byteLength(text) > MAX_PROMPT_NOTICE_BYTES) {
    return `${JSON.stringify({ version: 1, notices: [] })}\n`;
  }
  return text;
}

export function readPromptNotices(dir: string): PromptNoticeReceipts {
  const empty: PromptNoticeReceipts = new Map();
  try {
    if (!lstatSync(dir).isDirectory()) return empty;
    const path = join(dir, PROMPT_NOTICES);
    const entry = lstatSync(path, { throwIfNoEntry: false });
    if (!entry || !entry.isFile() || entry.size > MAX_PROMPT_NOTICE_BYTES) return empty;
    const fd = openSync(path, constants.O_RDONLY | (constants.O_NOFOLLOW ?? 0) | (constants.O_NONBLOCK ?? 0));
    try {
      const info = fstatSync(fd);
      if (!info.isFile() || info.size > MAX_PROMPT_NOTICE_BYTES) return empty;
      return parsePromptNotices(readFileSync(fd, "utf8"));
    } finally {
      closeSync(fd);
    }
  } catch {
    return empty;
  }
}

export function writePromptNotices(dir: string, receipts: PromptNoticeReceipts): boolean {
  try {
    if (!lstatSync(dir).isDirectory()) return false;
    const path = join(dir, PROMPT_NOTICES);
    const existing = lstatSync(path, { throwIfNoEntry: false });
    if (existing && !existing.isFile()) return false;
    const temp = join(dir, `${PROMPT_NOTICES}.${process.pid}.${randomBytes(8).toString("hex")}`);
    const fd = openSync(
      temp,
      constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | (constants.O_NOFOLLOW ?? 0),
      0o600,
    );
    try {
      try {
        writeFileSync(fd, serializePromptNotices(receipts));
        fsyncSync(fd);
      } finally {
        closeSync(fd);
      }
      renameSync(temp, path);
      return true;
    } catch (error) {
      try { rmSync(temp, { force: true }); } catch { /* Preserve the write failure. */ }
      throw error;
    }
  } catch {
    return false;
  }
}
