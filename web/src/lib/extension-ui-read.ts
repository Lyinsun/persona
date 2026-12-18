// The readers extension-ui.ts and extension-ui-v6.ts both use, in a module of their own so that neither imports the
// other's values (extension-ui.ts re-exports isHttps, which the views import from there).
import { BASE, stripBase } from "./base";
import type { UIAction, UIPush } from "./extension-ui";

export const isObject = (v: unknown): v is Record<string, unknown> => typeof v === "object" && v !== null && !Array.isArray(v);

function hasCtrlOrSpace(url: string): boolean {
  for (let i = 0; i < url.length; i++) {
    const c = url.charCodeAt(i);
    if (c <= 0x20 || c === 0x7f) return true;
  }
  return /\s/.test(url);
}

/** Only credential-free https links with an explicit authority and host open (the hub checks too). */
export function isHttps(url?: string): boolean {
  if (!url || hasCtrlOrSpace(url) || !/^https:\/\//i.test(url)) return false;
  const auth = url.slice(8).split(/[/?#]/, 1)[0];
  if (!auth || auth.includes("@") || auth.includes("\\")) return false;
  try {
    const u = new URL(url);
    return u.protocol === "https:" && u.hostname !== "" && u.username === "" && u.password === "";
  } catch {
    return false;
  }
}

const URL_SIGN_V1 = /^v1\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/;

/** Accepts credential-free https links (`isHttps`), plus — strictly on the same origin as the current page —
 *  short-lived signed `/api/v1/...?sig=v1.<claims>.<mac>` URLs (never `/auth/`, `/admin/`, `..`, `#`, or `?token=`).
 *  Under an `https://` page, `location.origin` is `https://`, so `http://` links stay blocked. */
export function safeExtensionOpenURL(raw?: string): string | undefined {
  if (!raw || hasCtrlOrSpace(raw) || raw.includes("\\")) return undefined;
  if (isHttps(raw)) {
    try {
      return new URL(raw).href;
    } catch {
      return undefined;
    }
  }
  if (typeof location === "undefined" || !location.origin || location.origin === "null") return undefined;
  if (raw.includes("#") || raw.startsWith("//")) return undefined;
  let u: URL;
  try {
    if (raw.startsWith("/api/v1/")) {
      u = new URL((BASE || "") + raw, location.origin);
    } else if (BASE && raw.startsWith(BASE + "/api/v1/")) {
      u = new URL(raw, location.origin);
    } else if (/^http:\/\//i.test(raw)) {
      const auth = raw.slice(7).split(/[/?#]/, 1)[0];
      if (!auth || auth.includes("@") || auth.includes("\\")) return undefined;
      u = new URL(raw);
    } else {
      return undefined;
    }
  } catch {
    return undefined;
  }
  if (u.origin !== location.origin || u.username || u.password || u.hash) return undefined;
  const rawBeforeQuery = raw.split("?", 1)[0];
  const rawPathPart = /^http:\/\//i.test(rawBeforeQuery)
    ? (() => {
        const rest = rawBeforeQuery.slice(7);
        const slash = rest.indexOf("/");
        return slash >= 0 ? rest.slice(slash) : "";
      })()
    : rawBeforeQuery;
  const rawPathLower = rawPathPart.toLowerCase();
  if (!rawPathPart || rawPathLower.includes("//") || rawPathLower.includes("%2f") || rawPathLower.includes("%5c")) return undefined;
  for (const seg of rawPathPart.split("/")) {
    let decoded = seg;
    try {
      decoded = decodeURIComponent(seg);
    } catch {
      return undefined;
    }
    if (decoded === "." || decoded === ".." || hasCtrlOrSpace(decoded)) return undefined;
  }
  const apiPath = stripBase(u.pathname, BASE);
  if (!apiPath.startsWith("/api/v1/") || apiPath.includes("//")) return undefined;
  if (apiPath === "/api/v1/auth" || apiPath.startsWith("/api/v1/auth/") ||
      apiPath === "/api/v1/admin" || apiPath.startsWith("/api/v1/admin/")) return undefined;
  if (u.searchParams.has("token")) return undefined;
  const sigs = u.searchParams.getAll("sig");
  if (sigs.length !== 1 || !URL_SIGN_V1.test(sigs[0])) return undefined;
  return u.href;
}

/** An action as the web uses it (an id at least), its push read too; undefined when it is not one. */
export function readAction(raw: unknown): UIAction | undefined {
  if (!isObject(raw) || typeof raw.id !== "string" || !raw.id) return undefined;
  const a: UIAction = { id: raw.id };
  if (typeof raw.confirm === "string") a.confirm = raw.confirm;
  if (raw.submit === true) a.submit = true;
  if (typeof raw.open === "string" && raw.open) a.open = raw.open;
  const p = readPush(raw.push);
  if (p) a.push = p;
  if (isObject(raw.values)) {
    const values = Object.fromEntries(Object.entries(raw.values).filter((e): e is [string, string] => typeof e[1] === "string"));
    if (Object.keys(values).length) a.values = values;
  }
  if (isObject(raw.set) && Object.keys(raw.set).length > 0) {
    a.set = raw.set;
  }
  return a;
}

/** A push as the web keeps it: the state as text (an extension may send an object: it gets it back as JSON). */
export function readPush(raw: unknown): UIPush | undefined {
  if (raw === true) return {};
  if (!isObject(raw)) return undefined;
  const p: UIPush = {};
  if (typeof raw.state === "string") p.state = raw.state;
  else if (raw.state !== undefined && raw.state !== null) p.state = JSON.stringify(raw.state);
  if (typeof raw.title === "string" && raw.title) p.title = raw.title;
  if (typeof raw.ui === "string" && raw.ui) p.ui = raw.ui;
  return p;
}
