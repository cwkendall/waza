import { useMemo } from "react";
import { useRuns } from "../hooks/useApi";
import { useRunFilters } from "../hooks/useRunFilters";
import TrendChart from "./TrendChart";
import type { DataPoint } from "./TrendChart";
import type { RunSummary } from "../api/client";
import RunFilterBar from "./RunFilterBar";
import {
  formatPercent,
  formatNumber,
  formatAICredits,
  formatDuration,
} from "../lib/format";

function formatShortDate(iso: string): string {
  const d = new Date(iso);
  return `${d.getMonth() + 1}/${d.getDate()}`;
}

const EMPTY_RUNS: RunSummary[] = [];

export default function TrendsPage() {
  const { data: runs, isLoading } = useRuns("timestamp", "asc");
  const runData = runs ?? EMPTY_RUNS;
  const filters = useRunFilters(runData);
  const filtered = filters.filtered;

  const passRateData: DataPoint[] = useMemo(
    () =>
      filtered.map((r: RunSummary) => ({
        label: formatShortDate(r.timestamp),
        value: r.taskCount > 0 ? r.passCount / r.taskCount : 0,
      })),
    [filtered],
  );

  const tokensData: DataPoint[] = useMemo(
    () =>
      filtered.map((r: RunSummary) => ({
        label: formatShortDate(r.timestamp),
        value: r.tokens,
      })),
    [filtered],
  );

  // Only runs with an authoritative AI-credit total are charted; legacy runs
  // are skipped rather than plotted as zero.
  const creditsData: DataPoint[] = useMemo(
    () =>
      filtered.flatMap((r: RunSummary) =>
        r.aiCredits == null
          ? []
          : [{
              label: formatShortDate(r.timestamp),
              value: r.aiCredits,
            }],
      ),
    [filtered],
  );

  const durationData: DataPoint[] = useMemo(
    () =>
      filtered.map((r: RunSummary) => ({
        label: formatShortDate(r.timestamp),
        value: r.duration,
      })),
    [filtered],
  );

  return (
    <div className="space-y-6">
      <h1 className="text-2xl font-semibold text-zinc-100">Trends</h1>
      {runs && <RunFilterBar filters={filters} total={runData.length} />}

      {isLoading && (
        <div className="grid gap-4 sm:grid-cols-2">
          {Array.from({ length: 4 }).map((_, i) => (
            <div
              key={i}
              className="h-[260px] animate-pulse rounded-lg border border-zinc-700 bg-zinc-800"
            />
          ))}
        </div>
      )}

      {!isLoading && filtered.length === 0 && (
        <div className="rounded-lg border border-zinc-700 bg-zinc-800 p-12 text-center text-zinc-500">
          No runs found.
        </div>
      )}

      {filtered.length > 0 && (
        <div className="grid gap-4 sm:grid-cols-2">
          <TrendChart
            title="Pass Rate"
            data={passRateData}
            formatValue={(v) => formatPercent(v)}
          />
          <TrendChart
            title="Tokens per Run"
            data={tokensData}
            formatValue={formatNumber}
          />
          <div data-testid="ai-credits-trend">
            {creditsData.length > 0 ? (
              <TrendChart
                title="AI Credits per Run"
                data={creditsData}
                formatValue={formatAICredits}
              />
            ) : (
              <div className="rounded-lg border border-zinc-700 bg-zinc-800 p-6 text-sm text-zinc-500">
                <div className="mb-2 font-medium text-zinc-300">
                  AI Credits per Run
                </div>
                AI Credit usage unavailable for these runs.
              </div>
            )}
            <p className="mt-2 text-sm text-zinc-400" role="status">
              {filtered.length - creditsData.length} of {filtered.length} runs
              have unavailable AI Credit usage and are not charted.
            </p>
          </div>
          <TrendChart
            title="Duration per Run"
            data={durationData}
            formatValue={formatDuration}
          />
        </div>
      )}
    </div>
  );
}
