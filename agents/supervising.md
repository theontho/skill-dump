# Supervising worker agents

When the owner asks you to supervise (hand work to worker agents), run this loop:

- **Queue the work.** File each next step as an issue in the project's tracker (GitHub issues when the repo has a remote; otherwise `ISSUES.md` in the repo). Each issue is a self-contained brief: goal, context and evidence, edit boundary, success criteria, validation commands, and dependencies on other issues. Public trackers get no private paths, hostnames or personal data.
- **Route by complexity, GitHub Copilot models only, thinking high:**
  - `github-copilot/gpt-6.3-astra:high` for hard, safety-critical or algorithmic work (data integrity, concurrency, format or protocol changes, performance architecture) and for independent reviews of it;
  - `github-copilot/claude-opus-5.6:high` for medium design-plus-implementation work and for reviewing astra's work;
  - `github-copilot/gpt-6.2-sol:high` for mechanical, well-specified work: scripted runs, docs, small fixes, data collection.
- **Isolate writers.** Give every writing worker its own git worktree and branch, one writer per worktree. Run work that uses shared machines (benchmarks, long jobs on a host) one at a time, so workers don't contend for CPU, disk or network or skew each other's timings.
- **Supervisor keeps authority.** Workers report back; you review the diff, rerun the project's gates, merge, and close the issue with the evidence. For safety-critical changes, get an independent review from a different model than the implementer before merging. Workers ask you (`contact_supervisor`) for decisions instead of guessing; answer from the issue's intent.
- **Keep the queue moving.** When a worker finishes, file follow-ups it uncovered, unblock dependent issues and launch the next ones. Report progress to the owner as issues close, not per tool call.
