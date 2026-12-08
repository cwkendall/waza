import { useMemo } from "react";
import { Download } from "lucide-react";
import KPICards, { KPICardsSkeleton } from "./KPICards";
import RunsTable, { RunsTableSkeleton } from "./RunsTable";
import { useSummary, useRuns } from "../hooks/useApi";
import { useRunFilters } from "../hooks/useRunFilters";
import { exportRunsToCSV } from "../lib/export";
import type { CostSource, RunSummary, SummaryResponse } from "../api/client";
import RunFilterBar from "./RunFilterBar";

const EMPTY_RUNS: RunSummary[] = [];

function summarizeRuns(runs: RunSummary[]): SummaryResponse {
  const totalRuns = runs.length;
  const totalTasks = runs.reduce((sum, run) => sum + run.taskCount, 0);
  const passCount = runs.reduce((sum, run) => sum + run.passCount, 0);
  const average = (value: (run: RunSummary) => number) =>
    totalRuns > 0 ? runs.reduce((sum, run) => sum + value(run), 0) / totalRuns : 0;
  const sources = new Set(runs.map((run) => run.costSource).filter(Boolean));
  const costSource =
    sources.size === 1 ? ([...sources][0] as CostSource) : sources.size > 1 ? "mixed" : undefined;
  // Match the server: average only runs that report AI credits, and leave the
  // average unavailable when none do.
  const credits = runs
    .map((run) => run.aiCredits)
    .filter((value): value is number => value != null);
  const avgAICredits =
    credits.length > 0
      ? credits.reduce((sum, value) => sum + value, 0) / credits.length
      : undefined;

  return {
    totalRuns,
    totalTasks,
    passRate: totalTasks > 0 ? (passCount / totalTasks) * 100 : 0,
    avgTokens: average((run) => run.tokens),
    avgPremiumRequests: average((run) => run.premiumRequests ?? 0),
    avgAICredits,
    avgCost: average((run) => run.cost),
    avgDuration: average((run) => run.duration),
    costSource,
  };
}

function ErrorBox({
  message,
  onRetry,
}: {
  message: string;
  onRetry: () => void;
}) {
  return (
    <div className="rounded-lg border border-red-500/30 bg-red-500/10 p-6 text-center">
      <p className="text-red-400">{message}</p>
      <button
        onClick={onRetry}
        className="mt-3 rounded bg-zinc-700 px-4 py-2 text-sm text-zinc-100"
      >
        Retry
      </button>
    </div>
  );
}

export default function Dashboard() {
  const summary = useSummary();
  const runs = useRuns();
  const runData = runs.data ?? EMPTY_RUNS;
  const filters = useRunFilters(runData);
  const filteredSummary = useMemo(
    () => summarizeRuns(filters.filtered),
    [filters.filtered],
  );
  const displayedSummary = filters.active ? filteredSummary : summary.data;

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between">
        <h1 className="text-2xl font-semibold text-zinc-100">Eval Runs</h1>
        {runData.length > 0 && (
          <button
            onClick={() => exportRunsToCSV(filters.filtered)}
            className="inline-flex items-center gap-1.5 rounded bg-zinc-700 px-3 py-1.5 text-sm text-zinc-100 hover:bg-zinc-600 transition-colors"
          >
            <Download className="h-3.5 w-3.5" />
            Export CSV
          </button>
        )}
      </div>

      {runs.data && <RunFilterBar filters={filters} total={runData.length} />}

      {summary.isLoading && <KPICardsSkeleton />}
      {summary.isError && (
        <ErrorBox
          message={
            summary.error instanceof Error
              ? summary.error.message
              : "Failed to load summary"
          }
          onRetry={() => void summary.refetch()}
        />
      )}
      {displayedSummary && <KPICards data={displayedSummary} />}

      {runs.isLoading && <RunsTableSkeleton />}
      {runs.isError && (
        <ErrorBox
          message={
            runs.error instanceof Error
              ? runs.error.message
              : "Failed to load runs"
          }
          onRetry={() => void runs.refetch()}
        />
      )}
      {runs.data && <RunsTable data={filters.filtered} />}
    </div>
  );
}
