import type { Job, JobStatus } from "./protocol";

export const filters = ["All", "Attention", "Active", "History"] as const;
export type Filter = (typeof filters)[number];

const statuses: Record<JobStatus, { label: string; filter: Exclude<Filter, "All">; rank: number }> = {
  needs_approval: { label: "Needs approval", filter: "Attention", rank: 0 },
  parked_approval: { label: "Approval parked", filter: "Attention", rank: 1 },
  needs_input: { label: "Needs input", filter: "Attention", rank: 2 },
  running: { label: "Running", filter: "Active", rank: 3 },
  queued: { label: "Queued", filter: "Active", rank: 4 },
  failed: { label: "Failed", filter: "History", rank: 5 },
  done: { label: "Done", filter: "History", rank: 5 },
  cancelled: { label: "Cancelled", filter: "History", rank: 5 },
};

export function jobStatus(job: Job) {
  if (job.status === "failed" && job.approvals?.[0]?.state === "indeterminate") {
    return { label: "Check outcome", filter: "Attention", rank: 0 } as const;
  }
  return statuses[job.status];
}

export function boardJobs(jobs: Map<string, Job>, filter: Filter, query: string) {
  const search = query.trim().toLowerCase();
  // Map insertion order breaks ties when timestamps are missing or equal.
  return Array.from(jobs.values()).reverse().filter((job) => {
    if (filter !== "All" && jobStatus(job).filter !== filter) return false;
    if (!search) return true;
    return [job.display_name, job.question, job.result_digest, job.error, job.progress?.label,
      job.progress?.tool, job.approvals?.[0]?.description, job.approvals?.[0]?.command]
      .some((value) => value?.toLowerCase().includes(search));
  }).sort((a, b) => jobStatus(a).rank - jobStatus(b).rank ||
    (Date.parse(b.updated_at ?? "") || 0) - (Date.parse(a.updated_at ?? "") || 0));
}

export function clockTime(timestamp?: string) {
  if (!timestamp || !Number.isFinite(Date.parse(timestamp))) return "";
  return new Date(timestamp).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
}
