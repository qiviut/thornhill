import { useMemo, useRef, useState } from "react";
import { boardJobs, clockTime, type Filter, filters, jobStatus } from "./board";
import { Icon } from "./Icon";
import type { Job } from "./protocol";

function JobCard({ job }: { job: Job }) {
  const approval = job.approvals?.[0];
  const parked = job.status === "parked_approval";
  const indeterminate = job.status === "failed" && approval?.state === "indeterminate";
  return (
    <article className={`job ${job.status}`}>
      <div className="job-title">
        <h3>{job.display_name}</h3>
        <span className="badge" role="status">{jobStatus(job).label}</span>
      </div>
      {job.status === "needs_input" && <p>{job.question}</p>}
      {approval && (job.status === "needs_approval" || parked || indeterminate) && (
        <div className="approval" role="alert">
          {approval.description && <p>{approval.description}</p>}
          {approval.command && <code>{approval.command}</code>}
          {approval.pattern_keys?.length ? <p>Scope: {approval.pattern_keys.join(", ")}</p> : null}
          {indeterminate ? (
            <p>Hermes did not confirm the decision. Thornhill won’t retry it. Resume to verify the outcome and request fresh approval if needed.</p>
          ) : parked ? (
            <p>No decision was made. The run has stopped. Ask to resume this job to request fresh approval if needed.</p>
          ) : approval.state === "sending" ? (
            <p>Waiting for Hermes to confirm the decision.</p>
          ) : (
            <p>Ask for details or a safer alternative, or tell the desk to allow once or deny once.</p>
          )}
        </div>
      )}
      {job.status === "running" && job.progress && (
        <p>{job.progress.state === "running" ? "" : "Last step · "}{job.progress.label || job.progress.tool}</p>
      )}
      {job.status === "done" && job.result_digest && <p>{job.result_digest}</p>}
      {job.status === "failed" && job.error && <p className="failure" role="alert">{job.error}</p>}
      {job.updated_at && <time dateTime={job.updated_at} title={job.updated_at}>{clockTime(job.updated_at)}</time>}
    </article>
  );
}

function EmptyBoard() {
  return (
    <div className="empty">
      <svg width="100" height="75" viewBox="0 0 100 75" aria-hidden="true">
        <ellipse cx="50" cy="63" rx="39" ry="4" fill="#eeede7" />
        <g strokeLinejoin="round" strokeLinecap="round" strokeWidth="1.6">
          <path d="M16 43 29 22h42l13 21v16q0 3-3 3H19q-3 0-3-3Z" fill="#edece3" stroke="#71817b" />
          <g transform="rotate(-9 50 36)">
            <rect x="30" y="12" width="40" height="37" rx="4" fill="#fffdf7" stroke="#71817b"/>
            <path d="M38 21h15" stroke="#eb7738" strokeWidth="3" />
            <path d="M38 28h23M38 34h17" stroke="#b6bab1" />
          </g>
          <path d="M16 43h21l5 8h16l5-8h21v16q0 3-3 3H19q-3 0-3-3Z" fill="#f9f8f2" stroke="#71817b"/>
          <path d="m18 18 4 4m-10 4 6 2m60-17 1 8m-5-3 9-2" stroke="#ed883c" strokeWidth="2"/>
        </g>
      </svg>
      <h3>No jobs yet</h3>
      <p>Ask Thornhill to take on a task.</p>
    </div>
  );
}

export function JobBoard({ jobs }: { jobs: Map<string, Job> }) {
  const [filter, setFilter] = useState<Filter>("All");
  const [query, setQuery] = useState("");
  const [searching, setSearching] = useState(false);
  const searchRef = useRef<HTMLInputElement>(null);
  const visible = useMemo(() => boardJobs(jobs, filter, query), [jobs, filter, query]);
  const attention = Array.from(jobs.values()).filter((job) => jobStatus(job).filter === "Attention").length;

  return (
    <section className="panel board" aria-labelledby="board-title">
      <div className="panel-header">
        <h2 id="board-title"><Icon name="layers" />Job board <span className="count">{jobs.size}</span></h2>
        <button type="button" className="icon" aria-label="Search jobs" title="Search jobs"
          aria-pressed={searching} onClick={() => {
            setSearching(!searching);
            setQuery("");
            if (!searching) requestAnimationFrame(() => searchRef.current?.focus());
          }}>
          <Icon name={searching ? "close" : "search"} size={19} />
        </button>
      </div>
      {searching && (
        <input ref={searchRef} type="search" className="search" value={query} onChange={(e) => setQuery(e.target.value)}
          aria-label="Search job names and details" placeholder="Search job names and details" />
      )}
      <div className="filters">
        {filters.map((name) => (
          <button type="button" key={name} aria-pressed={filter === name} onClick={() => {
            setFilter(name);
            if (name === "Attention") setQuery("");
          }}>
            {name}{name === "Attention" && attention > 0 && <span className="count" aria-live="polite">{attention}</span>}
          </button>
        ))}
      </div>
      <div className="job-list" key={filter}>
        {visible.length ? visible.map((job) => <JobCard key={job.id} job={job} />) :
          !jobs.size && filter === "All" && !query ? <EmptyBoard /> : (
            <div className="empty">
              <h3>{query ? "No matching jobs" : { All: "No jobs yet", Attention: "Nothing needs attention", Active: "No active jobs", History: "No past jobs" }[filter]}</h3>
              <button type="button" className="secondary" onClick={() => { setQuery(""); setFilter("All"); }}>View all jobs</button>
            </div>
          )}
      </div>
    </section>
  );
}
