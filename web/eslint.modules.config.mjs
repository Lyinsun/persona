// The feature-module boundary (#13434, #13430 section 6; docs/web/web.md "Modules"), over all of src (`npm run lint`'s
// second pass): Persona Core never reaches into a module, and a module reaches another only when its descriptor names it
// in `needs`. Only the module list (src/modules/index.ts, and standalone.ts, its part main.tsx imports) and the module
// host (src/core/module-host.ts) join them.
//
//   - outside src/modules: no import of a module's files (`modules/<id>/…`), static or dynamic; the list itself
//     (`./modules`, `../modules`) is the way in. Tests may reach a module's files to test them.
//   - src/core: not even the list: the host knows no module.
//   - src/modules/<id>: no import of another module's files, unless its module.ts names that module in `needs`, and
//     never of the list.
//
// The disables of these rules (and of persona-modules/boundary below) are counted by
// scripts/ci/web_module_boundary_ratchet.py: the count can only go down.
import { readdirSync, readFileSync } from "node:fs";
import { basename, dirname, isAbsolute, join, relative, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";
import parser from "@typescript-eslint/parser";
import hooks from "eslint-plugin-react-hooks";
import ts from "typescript";

const MODULES_DIR = new URL("./src/modules/", import.meta.url);

/** The modules (src/modules/<id>/module.ts) and the modules each names in `needs`. */
export function moduleNeeds() {
  return readdirSync(MODULES_DIR, { withFileTypes: true })
    .filter((e) => e.isDirectory() && readdirSync(new URL(`${e.name}/`, MODULES_DIR)).includes("module.ts"))
    .map((e) => {
      const source = readFileSync(new URL(`${e.name}/module.ts`, MODULES_DIR), "utf8");
      const needs = /\bneeds:\s*\[([^\]]*)\]/.exec(source)?.[1] ?? "";
      return { id: e.name, needs: [...needs.matchAll(/["']([a-z][a-z0-9-]*)["']/g)].map((m) => m[1]) };
    });
}

// the list is index.ts, and standalone.ts, its part main.tsx imports (src/modules/standalone.ts says why)
const INTO_A_MODULE = "(^|/)modules/(?!(index|standalone)$)[^/]+";
const outside = "Persona Core reaches a module only through the module list (src/modules/index.ts) and the module host (src/core/module-host.ts): docs/web/web.md \"Modules\".";
const inCore = "src/core knows no module: the module list registers them with the host (docs/web/web.md \"Modules\").";

/** no-restricted-imports and the same paths through a dynamic import(). */
function forbid(regexes, message) {
  const source = regexes.map((r) => `(${r})`).join("|");
  return {
    "no-restricted-imports": ["error", { patterns: regexes.map((regex) => ({ regex, message })) }],
    "no-restricted-syntax": ["error", { selector: `ImportExpression[source.value=/${source.replace(/\//g, "\\/")}/]`, message }],
  };
}

// The same boundary by where an import lands rather than how it is spelled: the specifier (or a template literal's
// static start) is resolved against the importing file, so `../../modules`, `../`, `./x/../../other` and
// import(`../modules/health/${x}`) are judged as what they reach. A template literal whose static start could still
// reach src/modules is refused: the boundary has to be readable.
const SRC = fileURLToPath(new URL("./src/", import.meta.url));
const MODULES = join(SRC, "modules");
const NEEDS = new Map(moduleNeeds().map(({ id, needs }) => [id, needs]));
const TEST = /\.test\.[cm]?[jt]sx?$/;

/** What a path under src reaches: the list, a module, somewhere under src/modules that can't be told, or nothing of them. */
function landing(abs, partial, incomplete = false) {
  const rel = relative(MODULES, abs);
  if (rel.startsWith("..") || isAbsolute(rel)) {
    if (!partial) return null;
    // a partial path (a template literal's start) that is an ancestor of src/modules may still reach into it, and so
    // may one whose last, unfinished segment begins a directory on the way (`../mod${x}`)
    if (!relative(abs, MODULES).startsWith("..")) return { kind: "unknown" };
    const toModules = relative(dirname(abs), MODULES);
    return incomplete && !toModules.startsWith("..") && toModules.split(sep)[0].startsWith(basename(abs)) ? { kind: "unknown" } : null;
  }
  if (rel === "") return partial ? { kind: "unknown" } : { kind: "list" };
  const [first, ...rest] = rel.split(sep);
  if (!rest.length && /^(index|standalone)(\.[cm]?[jt]sx?)?$/.test(first)) return { kind: "list" };
  if (incomplete && !rest.length) return { kind: "unknown" }; // `modules/hea${x}`: which module is not written
  return NEEDS.has(first) ? { kind: "module", id: first } : { kind: "unknown" };
}

/** Where the importing file is: in a module, in src/core, elsewhere in src, or the list's own directory. */
function placeOf(file) {
  const rel = relative(MODULES, file);
  if (!rel.startsWith("..") && !isAbsolute(rel)) {
    const parts = rel.split(sep);
    return parts.length > 1 ? { kind: "module", id: parts[0] } : { kind: "modules-root" };
  }
  const core = relative(join(SRC, "core"), file);
  if (!core.startsWith("..") && !isAbsolute(core)) return { kind: "core" };
  return { kind: "outside", test: TEST.test(file) };
}

function verdict(place, target) {
  if (!target || place.kind === "modules-root") return null;
  if (place.kind === "module") {
    if (target.kind === "module" && (target.id === place.id || (NEEDS.get(place.id) ?? []).includes(target.id))) return null;
    if (target.kind === "list") return `module "${place.id}" may not import the module list: the list imports the modules (docs/web/web.md "Modules").`;
    return `module "${place.id}" may import only the modules its module.ts names in \`needs\` (docs/web/web.md "Modules").`;
  }
  if (place.kind === "core") return inCore;
  if (place.test || target.kind === "list") return null;
  return outside;
}

// Shell implementations may compose one another. Pages and modules consume core/ui-contracts.
// Keep this boundary at the host level so ordinary view helpers and message body renderers remain reusable.
const HOSTS = new Set([
  "main", "App", "views/MacChrome", "views/side-panel-chunks",
  "views/Sidebar", "views/SidebarDerived", "views/SidebarRail", "views/SidebarRows",
  "views/ConversationRowDecorations", "views/assistant/AllChatsPopover",
  "views/PersonaAssistant", "views/PhoneTabBar", "views/SplitStage", "views/SidePanel", "views/Palette",
  "views/chat/ChatView", "views/chat/ChatHeaderActions", "views/chat/LeaderTimelineBar", "views/chat/Messages",
  "views/chat/MessageActions", "views/chat/ReplyBar", "views/chat/Composer", "views/chat/ComposerPanel",
  "views/chat/AgentStatusLine", "views/chat/RunningStatusBar",
]);
const CONTRACTS = "core/ui-contracts";
const SHELL_DIRS = ["core/shell", "views/shell", "shell"];
const pages = JSON.parse(readFileSync(new URL("../spec/ui-governance/page-exemptions.json", import.meta.url), "utf8")).pages;
const pageBodies = new Set(pages.filter((p) => p.client === "web").map((p) => p.path));
// changed_ratchets.py rejects new list items, including replacements. Audit mode also catches stale edges.
const debt = new Set(JSON.parse(readFileSync(new URL("./shell-imports.baseline.json", import.meta.url), "utf8")));
const srcPath = (file) => relative(SRC, file).split(sep).join("/");
const stem = (file) => file.replace(/\.[cm]?[jt]sx?$/, "");
const under = (path, dir) => path === dir || path.startsWith(dir + "/");

function shellHost(path) {
  return HOSTS.has(path) || SHELL_DIRS.some((dir) => under(path, dir)) || /^core\/[^/]+Slots$/.test(path);
}

function shellVerdict(file, abs, partial, audit) {
  if (TEST.test(file)) return null;
  const from = srcPath(file);
  const target = stem(srcPath(abs));
  if (under(from, CONTRACTS)) {
    if (under(target, CONTRACTS) || target.startsWith("lib/ui-placements-")) return null;
    return "The public shell contracts may only depend on placement readers and other contracts.";
  }
  const page = pageBodies.has("web/src/" + from);
  if (!page) {
    if (from.startsWith("core/") || shellHost(stem(from))) return null;
    // The existing conversation and sidebar implementations are split across sibling files.
    if (from.startsWith("views/chat/") && target.startsWith("views/chat/")) return null;
    if (/^views\/(Sidebar|sidebar-)/.test(from) && target.startsWith("views/Sidebar")) return null;
  }
  if (partial) {
    if (under(target, "core") || shellHost(target) || ["core", ...HOSTS, ...SHELL_DIRS].some((host) => host.startsWith(target))) {
      return "Use a literal import so the shell boundary can be checked.";
    }
    return null;
  }
  if (target === CONTRACTS || target === CONTRACTS + "/index") return null;
  if (!shellHost(target) && !under(target, CONTRACTS)) return null;
  // Resolve only protected imports. The debt key includes both concrete files, regardless of import spelling.
  const resolved = ts.resolveModuleName(abs, file, { moduleResolution: ts.ModuleResolutionKind.Bundler }, ts.sys);
  const edge = from + " -> " + srcPath(resolved.resolvedModule?.resolvedFileName ?? abs);
  if (audit) return edge;
  if (!page && debt.has(edge)) return null;
  return edge + ": import the public core/ui-contracts API instead of a shell implementation.";
}

const boundary = {
  meta: { type: "problem", schema: [{ enum: ["audit"] }] },
  create(context) {
    const file = context.filename ?? context.getFilename();
    const place = placeOf(file);
    const check = (node, source) => {
      if (!source) return;
      let spec = "", partial = false;
      if (source.type === "Literal" && typeof source.value === "string") spec = source.value;
      else if (source.type === "TemplateLiteral") {
        spec = source.quasis[0].value.cooked ?? "";
        partial = source.expressions.length > 0;
      }
      if (!spec) {
        if (!TEST.test(file)) context.report({ node, message: "Use a literal path or a template with a static directory for imports." });
        return;
      }
      spec = spec.split(/[?#]/)[0];
      if (!spec.startsWith(".") && !spec.startsWith("/src/")) return;
      const abs = spec.startsWith("/") ? resolve(SRC, "..", spec.slice(1)) : resolve(dirname(file), spec);
      const incomplete = partial && !spec.endsWith("/") && !spec.endsWith(".");
      const message = verdict(place, landing(abs, partial, incomplete)) ??
        shellVerdict(file, abs, partial, context.options[0] === "audit");
      if (message) context.report({ node: source, message });
    };
    return {
      ImportDeclaration: (n) => check(n, n.source),
      ExportNamedDeclaration: (n) => check(n, n.source),
      ExportAllDeclaration: (n) => check(n, n.source),
      TSImportType: (n) => check(n, n.source ?? n.argument?.literal),
      ImportExpression: (n) => check(n, n.source),
      TSExternalModuleReference: (n) => check(n, n.expression),
      CallExpression: (n) => { if (n.callee.name === "require") check(n, n.arguments[0]); },
    };
  },
};

// react-hooks only so the code's own disable comments for its rules resolve; none of its rules is on here
const base = {
  plugins: { "react-hooks": hooks, "persona-modules": { rules: { boundary } } },
  linterOptions: { reportUnusedDisableDirectives: false },
  languageOptions: { parser, parserOptions: { ecmaVersion: "latest", sourceType: "module", ecmaFeatures: { jsx: true } } },
};

const LIST = ["(^|/)modules/?$", "(^|/)modules/(index|standalone)(\\.[jt]sx?)?$"];

export default [
  { ...base, files: ["src/**/*.{ts,tsx,mts,cts,js,jsx,mjs,cjs}"], rules: { "persona-modules/boundary": "error" } },
  { ...base, files: ["src/**/*.ts", "src/**/*.tsx"], ignores: ["src/modules/**", "src/**/*.test.ts", "src/**/*.test.tsx"], rules: { "persona-modules/boundary": "error", ...forbid([INTO_A_MODULE], outside) } },
  { ...base, files: ["src/core/**/*.ts", "src/core/**/*.tsx"], rules: { "persona-modules/boundary": "error", ...forbid([INTO_A_MODULE, ...LIST], inCore) } },
  ...moduleNeeds().map(({ id, needs }) => {
    const allowed = [id, ...needs].join("|");
    const message = `module "${id}" may import only the modules its module.ts names in \`needs\`, and never the module list (docs/web/web.md "Modules").`;
    return {
      ...base,
      files: [`src/modules/${id}/**/*.ts`, `src/modules/${id}/**/*.tsx`],
      rules: {
        "persona-modules/boundary": "error",
        // spelled paths through src/modules; relative ones (`../other`, `../`) persona-modules/boundary resolves
        ...forbid([`(^|/)modules/(?!(${allowed})(/|$))[^/]+`, ...LIST], message),
      },
    };
  }),
];
