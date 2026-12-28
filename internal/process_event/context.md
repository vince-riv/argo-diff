# internal/process_event/

The orchestrator. `ProcessCodeChange()` in `code_change.go` is the whole business logic for one
event: resolve the PR, diff the matching ArgoCD applications, set a commit status, post a comment.

**Every source-control call goes through the `scm.Provider` passed in** — change request lookup,
changed files, commit statuses, comments (`scm.PostComments()`), and the comment `Dialect`. This
package imports no provider. Callers pick the provider from the `scm` registry.

It is always launched in a goroutine with a `sync.WaitGroup` and a `*error` out-parameter, so the
webhook server can return `200 OK` immediately while the run-once modes wait and turn `*callerErr`
into an exit code.

## Flow

1. **PR-only guard.** `eventInfo.PrNum <= 0` is an immediate error — push events are not supported.
2. **Refresh.** When `eventInfo.Refresh` is set (GitHub Actions mode, or an `argo diff` PR comment),
   `p.GetChangeRequest()` fills in `Sha`, `ChangeRef`, and `BaseRef` from the live PR. It returns
   a neutral `scm.ChangeRequest`; any of the three left empty fails the run.
3. **Changed files** via `p.ListChangedFiles()`, used downstream by the
   `manifest-generate-paths` filter. A failure here is recorded but not fatal.
4. **Optional match check.** If `RequireAppMatch()` (`ARGO_DIFF_REQUIRE_APP_MATCH=true`) and the
   event is not a refresh request, `argocd.HasMatchingApplications(ctx, eventInfo)` runs here — a
   cheap check (list + filter, no diffing) — and the function returns with no commit status and no
   comment at all if nothing matches. See "Reporting rules" below.

   The `!eventInfo.Refresh` bypass covers **two** cases, because `Refresh` carries two meanings.
   One is an explicit `argo diff` PR comment, so a human who asks for a diff always gets an answer.
   The other is **GitHub Actions mode, which sets `Refresh` unconditionally**
   (`github.Provider.EventFromCIEnv()`), making the flag inert there. That is intended, not an oversight:
   the flag suppresses commit-status chatter on org-wide webhook installs, and Actions mode skips
   commit statuses anyway and only runs where the action was deliberately added. `cmd/main.go` logs
   a warning if the flag is set under Actions. Keep `README.md`'s env var table in step with this.

   Actions mode is the *only* mode the flag is inert in. `-f` event-file mode decodes `Refresh`
   from the JSON's `refresh` key, which the README's example event omits — so it defaults to
   `false` and the match check does run. Don't describe the flag as webhook-only.
5. Commit status → `pending`.
6. `argocd.GetApplicationChanges(diffCtx, eventInfo)`.
7. Build the markdown, choose the final status, comment.

## Timeout budget

- `processTimeout()` reads `ARGO_DIFF_TIMEOUT` (Go duration string; a bare integer means seconds;
  invalid or non-positive falls back to `defaultProcessTimeout` = 3m). It exists because cost scales
  with the number of matching applications — each is a round trip to the argocd server.
- `reportReserve(timeout)` holds back `defaultReportReserve` = 30s for the closing GitHub calls, or
  half the budget when the timeout is under 60s.
- Diffing runs on `diffCtx` = parent minus the reserve. **Reporting runs on a context derived from
  `context.Background()`**, not from the parent — that is deliberate: when the parent is already
  past its deadline, a partial comment is far more useful than no comment (see 19faab8). The
  consequence is that a run can exceed `ARGO_DIFF_TIMEOUT` by up to the reserve.
- **Posting comments gets a second reserve of its own**, which starts when no other run for the same PR
  is posting (`Run.PostComments()`). So the overrun can reach two reserves, plus one for each run ahead.

## Reporting rules

- `notDiffed` (applications skipped because time ran out) forces `StatusFailure` and a non-nil
  `*callerErr`, and prepends a `> [!WARNING]` block naming them — capped at 20 names by
  `timeoutMarkdown()` so a change matching hundreds of apps can't crowd out the diffs. Reporting
  success on a partial diff is worse than failing.
- An application with `WarnStr` (its diff failed) is **fatal**: it counts as an error →
  `StatusFailure` + `*callerErr`, and its diffs are suppressed. Passed as
  `comment.AppMarkdownOpts.ErrStr`, which renders as a red `> [!CAUTION]` alert.
- An application with `NoticeStr` is **advisory**: its diffs render as normal with the notice above
  them, and `errorCount`, `firstError`, the status and `*callerErr` are all untouched. Passed as
  `comment.AppMarkdownOpts.NoticeStr`, which renders as a blue `> [!NOTE]` alert. Used when the diff
  is good but something alongside it degraded — today, an app-of-apps whose children couldn't be
  enumerated. It needs no term in the "should we comment at all" condition: `NoticeStr` is only ever
  set on an app that already has changed resources, so it implies `changeCount > 0`.
- **Ignorable folding.** `ignorable.LoadGlobal()` runs once per event; its warnings become
  comment-level notices through `config.AddNotice()`. For each application with changes,
  `ForApp(a.ArgoApp.GetAnnotations())` yields the policy; each resource goes through
  `AddIgnorableResourceDiff()` or `AddResourceDiff()`. Annotation problems are **advisory**: they are
  joined onto that application's `NoticeStr` (`joinNotice()`) and never touch `errorCount`,
  `firstError`, the status or `*callerErr`. Counting is unchanged: an app with only ignorable changes
  is still an app with changes. See `internal/ignorable/context.md`.
- The two travel in separate fields of `AppMarkdownOpts` rather than one string with an `"Error: "`
  prefix, which is what they used to share — severity a reader can see is worth a struct field.
- `CommentMarkdown.Notices` is set from `config.Notices()` — comment-level advisories that describe
  the environment, not this event. See `internal/config/context.md`.
- **A `NoticeStr` is a partial diff that deliberately does not fail the run**, which sits against
  the `notDiffed` rule above. The one producer is an app-of-apps whose children have changes and
  could not be enumerated (`internal/argocd/context.md`), so the comment is genuinely incomplete
  and the status is still `success`. That is a decision, not an oversight: the parent's own diff is
  good and worth showing, and the failure is usually an ArgoCD-side repository problem rather than
  anything about the PR. The notice says plainly that the child diffs are absent, which is what a
  reader needs to judge it. Revisit by routing it to `notDiffed` — but `timeoutMarkdown()`'s "ran
  out of time" wording would then be wrong for it and would need its own block.
- An app with a `NoticeStr` but no changed resources cannot happen today (`processTopLevelApp()`
  returns first), but the `else if` logs a warning rather than dropping the advisory in silence,
  since that invariant lives in another package.
- No changes, no warnings, and nothing skipped → `Run.PostComments()` is called with an **empty**
  body list, which clears out any stale argo-diff comments.
- Comments go through `scm.Run` (`scm.StartRun()` right after the PR-only guard), so overlapping runs
  for one PR don't create duplicates, and an event for a commit and base already being diffed is
  dropped (never a refresh). See `internal/scm/context.md`.
- `ARGO_DIFF_REQUIRE_APP_MATCH`'s no-match case returns before any status or comment call —
  not even the empty-body "clear stale comments" call above. So a PR that previously matched (and
  got a diff comment) and later stops matching keeps its stale comment under this flag.

## Tests

`code_change_test.go` covers the pure helpers — `processTimeout()`, `reportReserve()`,
`timeoutMarkdown()`. Those read env on each call, so `t.Setenv` works.

`process_test.go` drives `ProcessCodeChange()` end to end with an in-memory `fakeProvider` (it
records statuses and keeps posted comments, so a second run can reuse them) and replaces the two
argocd entry points through the package-level seams `getApplicationChanges` and
`hasMatchingApplications` (`fakeArgo()`). Add a case there for any change to the flow or the
reporting rules above.
