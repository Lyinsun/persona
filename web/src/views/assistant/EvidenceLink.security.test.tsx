// @vitest-environment jsdom
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import { EvidenceLink, EvidenceLinks } from "./EvidenceLink";

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("EvidenceLink URL validation", () => {
  it("renders valid PR/MR and external links", () => {
    const pr = renderToStaticMarkup(<EvidenceLink todoId="t1" link="https://github.com/org/repo/pull/12" />);
    expect(pr).toContain('href="https://github.com/org/repo/pull/12"');
    expect(pr).toContain("PR #12");
    expect(pr).toContain('rel="noopener noreferrer"');
  });

  it("rewrites same-port loopback hub links to relative in-app links when browsing via remote IP, leaving other ports external", () => {
    vi.stubGlobal("location", { origin: "http://192.0.2.50:18660", href: "http://192.0.2.50:18660/persona", pathname: "/persona", search: "" });
    const subagent = renderToStaticMarkup(<EvidenceLink todoId="t1" link="http://127.0.0.1:18660/s/m1/child-1" />);
    expect(subagent).toContain('data-decision-link="internal"');
    expect(subagent).toContain('href="/s/m1/child-1"');
    expect(subagent).not.toContain("127.0.0.1");

    const otherPort = renderToStaticMarkup(<EvidenceLink todoId="t1" link="http://127.0.0.1:5173/s/m1/child-1" />);
    expect(otherPort).toContain('data-decision-link="external"');
    expect(otherPort).toContain('href="http://127.0.0.1:5173/s/m1/child-1"');
  });

  it("drops links with credentials, backslash authority confusion, single-slash paths, or non-http schemes", () => {
    for (const bad of [
      "https://user:pass@example.com/org/repo/pull/12",
      "https://evil.example\\@example.com/org/repo/pull/12",
      "https:/org/repo/pull/12",
      "javascript:alert(1)",
      "https://example.com/\nfoo",
    ]) {
      expect(renderToStaticMarkup(<EvidenceLink todoId="t1" link={bad} />), bad).toBe("");
    }
  });
});


describe("structured decision evidence (#22595)", () => {
  it("renders each labelled URL and filters unsafe and self links independently", () => {
    const ask = { link: "https://example.com/legacy", links: [
      { label: "Preview", url: "https://example.com/preview" },
      { label: "Change", url: "https://github.com/org/repo/pull/12" },
      { label: "Unsafe", url: "javascript:alert(1)" },
      { label: "Credentials", url: "https://user:pass@example.com/" },
      { label: "Self", url: "https://example.com/todos/t1" },
    ] };
    const host = document.createElement("div");
    host.innerHTML = renderToStaticMarkup(<EvidenceLinks ask={ask} todoId="t1" />);
    expect([...host.querySelectorAll("a")].map(a => [a.textContent, a.getAttribute("href")])).toEqual([
      ["Preview", "https://example.com/preview"], ["Change", "https://github.com/org/repo/pull/12"],
    ]);
    for (const anchor of host.querySelectorAll("a")) {
      expect(anchor.target).toBe("_blank");
      expect(anchor.rel).toBe("noopener noreferrer");
      expect(anchor.getAttribute("aria-label")).toContain(anchor.textContent);
    }
  });
  it("preserves the legacy URL with absent or empty structured evidence", () => {
    for (const links of [undefined, []]) {
      const ask = { link: "https://github.com/org/repo/pull/12", links };
      expect(renderToStaticMarkup(<EvidenceLinks ask={ask} todoId="t1" />)).toContain("PR #12");
    }
  });
});

describe("task report links (#32747)", () => {
  it("opens a minted /report link as an in-app route on the current origin", () => {
    vi.stubGlobal("location", { origin: "http://192.0.2.50:18660", href: "http://192.0.2.50:18660/persona", pathname: "/persona", search: "" });
    const html = renderToStaticMarkup(
      <EvidenceLink todoId="t1" label="Full audit" link="https://hub.example.com/report/t1/rpt_abc123" />,
    );
    expect(html).toContain('data-decision-link="internal"');
    expect(html).toContain('href="/report/t1/rpt_abc123"');
    expect(html).not.toContain("hub.example.com");
    expect(html).toContain("Full audit");
  });
});
