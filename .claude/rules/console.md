---
paths:
  - "web/**"
  - "pkg/console/**"
  - "pkg/gcp/console/**"
  - "pkg/aws/console/**"
---
# Console

- **Design first.** A new screen or a changed layout is drawn in the design studio first, project
  `local-stack`, and the design is updated when the built UI changes. Build from the studio frame,
  not from a description. Use the `design-studio:design-studio` skill.
- **Existing parts only.** Use the shadcn components in `web/src/components/ui`, CodeMirror for
  editors and viewers, lucide icons and the Tailwind tokens in the theme. Don't hand-roll an editor,
  a table or a dialog the libraries already have.
- **The bundle ships in git.** After changing `web/`, run `npm run build` (tsc strict, then vite into
  `../pkg/console/dist`) and commit dist with the change, once per pull request. Rebuilding on
  every commit of parallel branches made dist conflict at merge; rebuild after merging main instead.
  The `console-dist` hook refuses `gh pr create` when `web/` changed and dist didn't.
- **No linter.** `tsc` with `strict`, `noUnusedLocals` and `noUnusedParameters` is the check
  (`web/tsconfig.json`); it covers `src`, `e2e` and the config files.
- **Resource catalogs are generated.** gcp: edit `pkg/gcp/console/collections.txt`, then
  `go run ./pkg/gcp/console/gencatalog`. aws: edit `pkg/aws/console/types.txt` (and
  `gencatalog/main.go` for a new service), then `go run ./pkg/aws/console/gencatalog`. Commit
  `catalog.json`.
- **e2e finds things by role and text**, never by class name (commit `ea75a37`).
- **Copy** follows the `human-product-copy` skill and gets a copy review before the work is done.
- **No sign-in.** The console is a single-page app on the stack's own API, open to anyone who can reach
  the port. Don't add auth to it.
