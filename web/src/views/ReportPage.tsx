// Task-private Markdown report page for decision/acceptance card links (#32747). The server
// stored the local report's bytes under the task; this page fetches them with the normal
// authenticated API and renders the full text with the shared Markdown renderer.
import { useCallback, useEffect, useState } from "react";
import { t } from "../i18n";
import { apiBlob, errorText, isAbort } from "../lib/api";
import { navigate, type Route } from "../lib/router";
import { MANAGER_HEADER, defaultManager } from "../lib/manager-choice";
import { Markdown } from "../ui/Markdown";
import { Button, Loading } from "../ui/atoms";
import { Icon } from "../ui/icons";

type ReportRoute = Extract<Route, { name: "report" }>;

type Phase = { kind: "loading" } | { kind: "ready"; text: string; mime: string } | { kind: "error"; message: string; notFound?: boolean };

export function ReportPage({ route }: { route: ReportRoute }) {
  const [phase, setPhase] = useState<Phase>({ kind: "loading" });
  const [attempt, setAttempt] = useState(0);
  const manager = route.manager ?? defaultManager();

  const goBack = useCallback(() => {
    navigate({ name: "todos", id: route.todoId }, true);
  }, [route.todoId]);

  const retry = useCallback(() => setAttempt((n) => n + 1), []);

  const load = useCallback(async () => {
    const ac = new AbortController();
    setPhase({ kind: "loading" });
    try {
      const path = `/todos/${encodeURIComponent(route.todoId)}/reports/${encodeURIComponent(route.reportId)}`;
      const blob = await apiBlob(path, {
        signal: ac.signal,
        headers: { [MANAGER_HEADER]: manager },
      });
      const text = await blob.text();
      if (ac.signal.aborted) return;
      setPhase({ kind: "ready", text, mime: blob.type });
    } catch (err) {
      if (ac.signal.aborted || isAbort(err)) return;
      const status = (err as { status?: number })?.status;
      setPhase({ kind: "error", message: errorText(err), notFound: status === 404 });
    }
    return () => ac.abort();
  }, [route.todoId, route.reportId, manager, attempt]);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <main className="mx-auto flex min-h-dvh w-full max-w-3xl flex-col bg-bg px-4 py-6 sm:px-8">
      <header className="mb-4 flex items-center justify-between gap-3">
        <button
          type="button"
          onClick={goBack}
          className="inline-flex min-w-0 items-center gap-1.5 rounded-control text-label font-medium text-accent-ink hover:underline"
        >
          <Icon name="back" size={14} />
          <span className="truncate">{t("report.back_to_task")}</span>
        </button>
      </header>

      {phase.kind === "loading" && (
        <div className="flex flex-1 items-center justify-center py-24">
          <Loading label={t("report.loading")} />
        </div>
      )}

      {phase.kind === "error" && (
        <div className="flex flex-col items-center gap-3 py-24 text-center">
          <Icon name="info" size={22} className="text-red" />
          <p className="text-meta text-red" role="alert">
            {phase.notFound ? t("report.not_found") : t("report.failed", { error: phase.message })}
          </p>
          <div className="flex flex-wrap justify-center gap-2">
            <Button tone="primary" onClick={retry}>
              {t("report.retry")}
            </Button>
            <Button tone="secondary" onClick={goBack}>
              {t("report.back_to_task")}
            </Button>
          </div>
        </div>
      )}

      {phase.kind === "ready" && (
        <article className="rounded-card bg-surface p-5 shadow-card sm:p-8">
          {phase.mime.includes("plain") ? (
            <pre className="whitespace-pre-wrap break-words font-mono text-meta leading-relaxed text-ink">{phase.text}</pre>
          ) : (
            <Markdown text={phase.text} />
          )}
        </article>
      )}
    </main>
  );
}
