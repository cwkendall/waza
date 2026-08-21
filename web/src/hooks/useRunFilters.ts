import { useMemo, useState } from "react";
import type { RunSummary } from "../api/client";

export type FacetKey = "skills" | "specs" | "tasks" | "taskStatuses" | "engines" | "models" | "outcomes";
export type Period = "all" | "7d" | "30d" | "90d" | "custom";

type Selections = Record<FacetKey, string[]>;

const emptySelections = (): Selections => ({
  skills: [],
  specs: [],
  tasks: [],
  taskStatuses: [],
  engines: [],
  models: [],
  outcomes: [],
});

function unique(values: string[]): string[] {
  return [...new Set(values.filter(Boolean))].sort();
}

function matches(selected: string[], values: string[]): boolean {
  return selected.length === 0 || selected.some((value) => values.includes(value));
}

export function useRunFilters(runs: RunSummary[]) {
  const [now] = useState(Date.now);
  const [selected, setSelected] = useState<Selections>(emptySelections);
  const [period, setPeriod] = useState<Period>("all");
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");

  const options = useMemo(
    () => ({
      skills: unique(runs.flatMap((run) => run.skills ?? [])),
      specs: unique(runs.map((run) => run.spec)),
      tasks: unique(runs.flatMap((run) => run.taskIds ?? [])),
      taskStatuses: unique(runs.flatMap((run) => run.taskStatuses ?? [])),
      engines: unique(runs.map((run) => run.engine ?? "")),
      models: unique(runs.map((run) => run.model)),
      outcomes: unique(runs.map((run) => run.outcome)),
    }),
    [runs],
  );

  const filtered = useMemo(() => {
    const periodDays = period === "7d" ? 7 : period === "30d" ? 30 : period === "90d" ? 90 : 0;
    const cutoff = periodDays > 0 ? now - periodDays * 24 * 60 * 60 * 1000 : 0;
    const fromTime = period === "custom" && from ? new Date(from).getTime() : 0;
    const toTime = period === "custom" && to ? new Date(to).getTime() + 60_000 - 1 : 0;

    return runs.filter((run) => {
      const timestamp = new Date(run.timestamp).getTime();
      return (
        matches(selected.skills, run.skills ?? []) &&
        matches(selected.specs, [run.spec]) &&
        matches(selected.tasks, run.taskIds ?? []) &&
        matches(selected.taskStatuses, run.taskStatuses ?? []) &&
        matches(selected.engines, run.engine ? [run.engine] : []) &&
        matches(selected.models, [run.model]) &&
        matches(selected.outcomes, [run.outcome]) &&
        (!cutoff || timestamp >= cutoff) &&
        (!fromTime || timestamp >= fromTime) &&
        (!toTime || timestamp <= toTime)
      );
    });
  }, [runs, selected, period, from, to, now]);

  const active =
    Object.values(selected).some((values) => values.length > 0) ||
    period !== "all";

  const toggle = (facet: FacetKey, value: string) => {
    setSelected((current) => ({
      ...current,
      [facet]: current[facet].includes(value)
        ? current[facet].filter((item) => item !== value)
        : [...current[facet], value],
    }));
  };

  const clear = () => {
    setSelected(emptySelections());
    setPeriod("all");
    setFrom("");
    setTo("");
  };

  return {
    active,
    clear,
    filtered,
    from,
    options,
    period,
    selected,
    setFrom,
    setPeriod,
    setTo,
    to,
    toggle,
  };
}

export type RunFilters = ReturnType<typeof useRunFilters>;
