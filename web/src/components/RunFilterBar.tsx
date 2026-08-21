import type { FacetKey, RunFilters } from "../hooks/useRunFilters";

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
  if (options.length === 0) return null;

  return (
    <details className="relative">
      <summary
        aria-label={`Filter by ${label}`}
        className="flex cursor-pointer list-none items-center gap-2 rounded border border-zinc-700 bg-zinc-900 px-3 py-1.5 text-sm text-zinc-200 hover:border-zinc-600"
      >
        <span>{label}</span>
        {selected.length > 0 && (
          <span className="rounded-full bg-blue-500/20 px-1.5 text-xs text-blue-300">
            {selected.length}
          </span>
        )}
      </summary>
      <div className="absolute left-0 z-20 mt-1 max-h-72 min-w-56 overflow-auto rounded border border-zinc-700 bg-zinc-900 p-2 shadow-xl">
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
    </details>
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
    <div className="space-y-3 rounded-lg border border-zinc-700 bg-zinc-800 p-3">
      <div className="flex flex-wrap items-center gap-2">
        <FacetMenu facet="skills" label="Skill" filters={filters} />
        <FacetMenu facet="specs" label="Eval" filters={filters} />
        <FacetMenu facet="tasks" label="Task" filters={filters} />
        <FacetMenu facet="engines" label="Engine" filters={filters} />
        <FacetMenu facet="models" label="Model" filters={filters} />
        <FacetMenu facet="outcomes" label="Outcome" filters={filters} />

        <label className="flex items-center gap-2 text-xs font-medium text-zinc-400">
          Period
          <select
            aria-label="Period"
            value={filters.period}
            onChange={(event) => filters.setPeriod(event.target.value as RunFilters["period"])}
            className="rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-200"
          >
            <option value="all">All time</option>
            <option value="7d">Last 7 days</option>
            <option value="30d">Last 30 days</option>
            <option value="90d">Last 90 days</option>
            <option value="custom">Custom</option>
          </select>
        </label>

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

      {filters.period === "custom" && (
        <div className="flex flex-wrap items-center gap-3 border-t border-zinc-700 pt-3">
          <label className="flex items-center gap-2 text-xs font-medium text-zinc-400">
            From
            <input
              aria-label="From"
              type="date"
              value={filters.from}
              onChange={(event) => filters.setFrom(event.target.value)}
              className="rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-200"
            />
          </label>
          <label className="flex items-center gap-2 text-xs font-medium text-zinc-400">
            To
            <input
              aria-label="To"
              type="date"
              value={filters.to}
              onChange={(event) => filters.setTo(event.target.value)}
              className="rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-200"
            />
          </label>
        </div>
      )}
    </div>
  );
}
