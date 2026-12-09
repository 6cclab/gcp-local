# Commits, pull requests and docs

- **Commit subject:** `Area: what changed, in plain words`, e.g. `Console: a favicon per cloud, and the
  tab names its console`, `aws-local acceptance: run twice the CPUs at once, at most 16`. No
  conventional-commit prefixes.
- **Pull request body** (see #98 to #101):
  - **What** (or an opening paragraph): the problem, with the evidence that showed it (a run id, a
    measurement), then the change.
  - **Tests**: what ran and the measured result (`17/17 in 3.9 min`, `passes 20 times with -race`),
    and a mutation check: "breaking X fails Y". Say what you tried and reverted, and why.
  - **Not yet**: what's left out on purpose.
- **Docs ship in the same pull request as the feature:** the service's README section, its BRIEF.md
  phase (what's built, what isn't), and `docs/aws-local.md` or `docs/github-local.md` where they
  apply. Write them with the `documentation` skill. README is for users; implementation notes go in
  BRIEF.md.
- README's voice: short plain sentences, concrete commands and numbers, no marketing. Match it.
