import { describe, expect, it } from "vitest";
import { boardJobs, clockTime } from "./board";
import type { Job } from "./protocol";

const jobs = new Map<string, Job>();
for (const job of [
  { id: "1", status: "done", display_name: "Release notes", result_digest: "Draft ready" },
  { id: "2", status: "running", display_name: "Review", updated_at: "2026-03-01T10:00:00Z" },
  { id: "3", status: "running", display_name: "Index", updated_at: "2026-03-01T09:00:00Z" },
  { id: "4", status: "parked_approval", display_name: "Sync" },
  { id: "5", status: "needs_input", display_name: "Schedule", question: "Friday?" },
  { id: "6", status: "failed", display_name: "Publish", approvals: [{ id: "a", state: "indeterminate", allow_permanent: false }] },
  { id: "7", status: "needs_approval", display_name: "Backup", approvals: [{ id: "b", state: "pending", command: "archive invoices", allow_permanent: false }] },
] satisfies Job[]) jobs.set(job.id, job);

describe("operator board", () => {
  it("prioritizes decisions and uncertain outcomes while keeping every job visible", () => {
    expect(boardJobs(jobs, "All", "").map((j) => j.id)).toEqual(["7", "6", "4", "5", "2", "3", "1"]);
    expect(boardJobs(jobs, "Attention", "").map((j) => j.id)).toEqual(["7", "6", "4", "5"]);
    expect(boardJobs(jobs, "Active", "").map((j) => j.id)).toEqual(["2", "3"]);
    expect(boardJobs(jobs, "History", "").map((j) => j.id)).toEqual(["1"]);
  });

  it("searches visible job details within the selected filter", () => {
    expect(boardJobs(jobs, "All", " INVOICES ")[0].id).toBe("7");
    expect(boardJobs(jobs, "Attention", "friday")[0].id).toBe("5");
    expect(boardJobs(jobs, "History", "ready")[0].id).toBe("1");
    expect(boardJobs(jobs, "Active", "ready")).toEqual([]);
  });

  it("does not display broken timestamps", () => {
    expect(clockTime("unknown")).toBe("");
    expect(clockTime()).toBe("");
  });
});
