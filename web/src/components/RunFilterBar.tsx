import { useId } from "react";
import { CalendarDays, ChevronDown } from "lucide-react";
import type { FacetKey, RunFilters } from "../hooks/useRunFilters";

const panelClassName =
  "run-filter-popover z-20 min-w-56 rounded border border-zinc-700 bg-zinc-900 p-2 text-zinc-200 shadow-xl";

const triggerClassName =
  "flex items-center gap-2 rounded border border-zinc-700 bg-zinc-900 px-3 py-1.5 text-sm text-zinc-200 transition-colors hover:border-zinc-600 focus:outline-none focus:ring-2 focus:ring-blue-500/50";

function FacetMenu({
  facet,
  label,
  filters,
}: {
  facet: FacetKey;
  label: string;
  filters: RunFilters;
}) {
  const options = filters.options[facet];
  const selected = filters.selected[facet];
  const popoverId = `run-filter-${useId()}`;
  if (options.length === 0) return null;

  const valueLabel =
    selected.length === 1 ? `${label}: ${selected[0]}` : selected.length > 1 ? `${label} (${selected.length})` : label;

  return (
    <div>
      <button
        type="button"
        popoverTarget={popoverId}
        aria-label={`Filter by ${label}`}
        className={triggerClassName}
      >
        <span className={selected.length > 0 ? "max-w-48 truncate text-blue-300" : undefined}>
          {valueLabel}
        </span>
        <ChevronDown aria-hidden className="h-3.5 w-3.5 text-zinc-500" />
      </button>
      <div
        id={popoverId}
        popover="auto"
        className={`${panelClassName} max-h-72 overflow-auto`}
      >
        {options.map((option) => (
          <label
            key={option}
            className="flex cursor-pointer items-center gap-2 rounded px-2 py-1.5 text-sm text-zinc-200 hover:bg-zinc-800"
          >
            <input
              type="checkbox"
              checked={selected.includes(option)}
              onChange={() => filters.toggle(facet, option)}
              className="accent-blue-500"
            />
            <span className="max-w-72 break-words">{option}</span>
          </label>
        ))}
      </div>
    </div>
  );
}

function DateMenu({ filters }: { filters: RunFilters }) {
  const popoverId = `run-filter-${useId()}`;
  const presets: Array<{ value: RunFilters["period"]; label: string }> = [
    { value: "all", label: "All time" },
    { value: "7d", label: "Last 7 days" },
    { value: "30d", label: "Last 30 days" },
    { value: "90d", label: "Last 90 days" },
    { value: "custom", label: "Custom range" },
  ];
  const selectedLabel = presets.find((preset) => preset.value === filters.period)?.label;

  return (
    <div>
      <button
        type="button"
        popoverTarget={popoverId}
        aria-label="Filter by Date"
        className={triggerClassName}
      >
        <CalendarDays aria-hidden className="h-3.5 w-3.5 text-zinc-500" />
        <span className={filters.period !== "all" ? "text-blue-300" : undefined}>
          {filters.period === "all" ? "Date" : selectedLabel}
        </span>
        <ChevronDown aria-hidden className="h-3.5 w-3.5 text-zinc-500" />
      </button>
      <div id={popoverId} popover="auto" className={panelClassName}>
        <fieldset>
          <legend className="sr-only">Date range</legend>
          {presets.map((preset) => (
            <label
              key={preset.value}
              className="flex cursor-pointer items-center gap-2 rounded px-2 py-1.5 text-sm text-zinc-200 hover:bg-zinc-800"
            >
              <input
                type="radio"
                name="run-period"
                value={preset.value}
                checked={filters.period === preset.value}
                onChange={() => filters.setPeriod(preset.value)}
                className="accent-blue-500"
              />
              {preset.label}
            </label>
          ))}
        </fieldset>

        {filters.period === "custom" && (
          <div className="mt-2 space-y-2 border-t border-zinc-700 pt-2">
            <label className="block text-xs font-medium text-zinc-400">
              From
              <input
                aria-label="From"
                type="datetime-local"
                step="60"
                value={filters.from}
                onChange={(event) => filters.setFrom(event.target.value)}
                className="mt-1 block w-full rounded border border-zinc-700 bg-zinc-950 px-2 py-1.5 text-sm text-zinc-200 focus:border-blue-500 focus:outline-none"
              />
            </label>
            <label className="block text-xs font-medium text-zinc-400">
              To
              <input
                aria-label="To"
                type="datetime-local"
                step="60"
                value={filters.to}
                onChange={(event) => filters.setTo(event.target.value)}
                className="mt-1 block w-full rounded border border-zinc-700 bg-zinc-950 px-2 py-1.5 text-sm text-zinc-200 focus:border-blue-500 focus:outline-none"
              />
            </label>
          </div>
        )}
      </div>
    </div>
  );
}

export default function RunFilterBar({
  filters,
  total,
}: {
  filters: RunFilters;
  total: number;
}) {
  return (
    <div className="rounded-lg border border-zinc-700 bg-zinc-800 p-3">
      <div className="flex flex-wrap items-center gap-2">
        <FacetMenu facet="skills" label="Skill" filters={filters} />
        <FacetMenu facet="specs" label="Eval" filters={filters} />
        <FacetMenu facet="tasks" label="Task" filters={filters} />
        <FacetMenu facet="taskStatuses" label="Task status" filters={filters} />
        <FacetMenu facet="engines" label="Engine" filters={filters} />
        <FacetMenu facet="models" label="Model" filters={filters} />
        <FacetMenu facet="outcomes" label="Outcome" filters={filters} />
        <DateMenu filters={filters} />

        <span className="ml-auto text-sm text-zinc-400">
          {filters.filtered.length} of {total} runs
        </span>
        {filters.active && (
          <button
            type="button"
            onClick={filters.clear}
            className="rounded px-2 py-1.5 text-sm text-blue-400 hover:bg-zinc-700"
          >
            Clear filters
          </button>
        )}
      </div>
    </div>
  );
}
