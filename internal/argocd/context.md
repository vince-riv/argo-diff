# internal/argocd/

Wrapper around the **`argocd` CLI** — not an HTTP API client. Everything here ends up as an
`exec.CommandContext` invocation of `argocd app list|get|manifests|diff` or `argocd version`.

## Files

| File | Contents |
| ---- | -------- |
| `argocd_client.go` | CLI argv construction, `execArgoCdCli`, and the parsers for its output |
| `helper.go` | The public entry points: `ConnectivityCheck()`, `GetApplicationChanges()`, plus application matching (`filterApplications`, `checkSource`, `gitRepoMatch`) and app-of-apps handling |
| `concurrency.go` | `runWithLimit()` — the bounded worker pool `GetApplicationChanges()` diffs applications through — and `maxWorkers()`, which reads `ARGO_DIFF_MAX_WORKERS` |
| `application.go` | Trimmed-down copies of ArgoCD's `Application` types — only the fields used here, so the ArgoCD source tree isn't a dependency |
| `filter_manifest_paths.go` | `FilterApplicationsByPath()` — the `argocd.argoproj.io/manifest-generate-paths` filter |
| `types.go` | `AppResource`, `ApplicationResourcesWithChanges`, `K8sManifest` |

## CLI invocation

`init()` builds `commonCliArgv` once from the environment: `--server`, `--auth-token`, and
optionally `--insecure`, `--plaintext`, `--grpc-web`, `--grpc-web-root-path`. It also captures
`ARGOCD_OPTS` and validates `ARGOCD_APP_DIFF_SERVER_SIDE_DIFF` (must be `true`/`false`).

### `ARGOCD_APP_DIFF_OPTS`

Extra args for `argocd app diff`, and only that subcommand (not `app manifests`, `list`,
`version`). The motivating case is `--server-side-diff-concurrency=1`: the CLI sends one
`ServerSideDiff` call per ~250 KB batch, all at once by default, and each makes argocd-server parse
the full OpenAPI schema, so a large app (big CRDs) can OOMKill argocd-server. `ARGOCD_OPTS` cannot
carry it — the CLI reads `ARGOCD_OPTS` only for root persistent flags, and subcommand flags ignore
it.

`init()` calls `parseAppDiffOpts()` once. It splits the string with `internal/shellquote` (a copy of
`go-shellquote`, which the CLI uses for `ARGOCD_OPTS`), so a quoted value with spaces stays one arg. The result goes in
`appDiffOpts`; an error goes in `appDiffOptsErr`, which `ValidateConfig()` returns and `cmd/main.go`
fatals on. `init()` must not fatal itself, since tests load the package. `diffApplication()`
appends `appDiffOpts` last, after `--server-side-diff=…`, on both the single- and multi-revision
paths.

`rejectedAppDiffFlags` lists flags that are an error in `--flag`, `--flag=value`, or shorthand
(`-N`, `-Nvalue`, `-N=value`) form:

- Flags argo-diff sets itself, where a later value would silently win: `--revision`, `--revisions`,
  `--source-positions`, `--source-names`, `--app-namespace`/`-N`, `--server-side-diff` (which has
  its own env var).
- `--exit-code`, `--diff-exit-code`: they change the exit code argo-diff reads as "has changes".
- `--local`, `--local-repo-root`, `--server-side-generate`, `--local-include`: they diff against
  something other than the PR revision.
- Global flags in `commonCliArgv` (`--server`, `--auth-token`, `--insecure`, `--plaintext`,
  `--grpc-web`, `--grpc-web-root-path`). The opts come after `commonCliArgv` and pflag keeps the
  last value, so `--server` would send `app diff` to a different server than `app list` and
  `app manifests`.
- `--header`/`-H`: it can carry credentials, and the opts are logged at info level by
  `execArgoCdCli` and put into `diffApplication()`'s error text. Headers belong in `ARGOCD_OPTS`,
  which is never logged in full: `logTraceCommandEnv()` redacts it, `ARGOCD_APP_DIFF_OPTS`, and every
  credential env var argo-diff reads (`config.SensitiveEnvVars`) when it logs the child's environment at
  trace level. It logs a value in full only for `config.NonSensitiveEnvVars` and `loggableEnvVars`, and
  just the name of any other variable, since the inherited environment can hold unknown credentials. `config.RedactValue()` keeps the first 2 and last 1 characters, and nothing of a
  value shorter than 12. For the same reason, no `parseAppDiffOpts()` error quotes the env value or
  any of its tokens.

It also rejects positional arguments. `argocd app diff` takes exactly one (the app name), so a
stray word (eg: `server-side-diff-concurrency=1` without its dashes) or anything after a bare `--`
makes the CLI print help and exit 2 on every diff. A non-flag token is allowed only right after a
flag that could take it as its value (`--flag` with no `=`, or a bare `-X`). A stray word after a
boolean flag (`--refresh stray`) still gets through, because telling boolean flags apart needs the
CLI's flag types; the docs ask for `--flag=value` form.

Anything else passes through unchecked; the CLI validates its own flag names (but not positional
arguments, hence the check above). A shorthand cluster such as `-xN` is not inspected.

**Do not grow the rejected list into "every global flag".** Only flags argo-diff itself sets (a later
value would silently override it), plus `--header` for logging, are rejected. Other connection
flags such as `--core`, `--port-forward`, `--config` or `--argocd-context` are deliberately allowed,
even though they make `app diff` connect differently from `app list`/`app manifests`: the operator
who sets `ARGOCD_APP_DIFF_OPTS` also sets `ARGOCD_OPTS`, so this is a guard against mistakes, not
against the operator (maintainer decision on #402).

`execArgoCdCli` is a **package-level `var`, so tests can replace it** — that is the main mocking
seam for this package (see `addNotice` below for the other one). It prepends `commonCliArgv`, sets
`KUBECTL_EXTERNAL_DIFF=diff -u` (hence `diffutils` in the Dockerfile), and re-injects `ARGOCD_OPTS`.

**`commonCliArgv` must never be combined with per-call `args` via a plain `append`.** Depending on
how many optional flags `init()` set, `commonCliArgv` can end up with spare capacity; `append`
would then write the per-call args into that shared backing array, so a call running concurrently
on another goroutine can observe (or clobber) another call's argv — silently diffing the wrong
application. `execArgoCdCli` uses `slices.Concat(commonCliArgv, args)` instead, which always
allocates a fresh backing array. `TestExecArgoCdCliConcurrentArgvIsolation` in
`argocd_client_test.go` is the only test in this package that exercises the real, unmocked argv
construction (everything else replaces `execArgoCdCli` wholesale) — it reproduces a
`commonCliArgv` with spare capacity and asserts many concurrent calls each observe exactly their
own args, via a fake `argocd` shell script pointed to by `ARGOCD_CLI_CMD_NAME`. Run with `-race`.

`argocdCmdFromEnv()` honors `ARGOCD_CLI_CMD_NAME` (default `argocd`).

### Output parsing

- **`argocd app diff` exits 1 when there are differences.** That is the success path: an
  `*exec.ExitError` with code 1 *and* non-empty stdout is parsed into `[]AppResource`. Any other
  exit is a real failure and is wrapped with stderr. Do not "fix" this by treating exit 1 as an
  error.
- Per-resource diffs are split on `"\n\n====="`, then the header line
  `===== group/Kind namespace/name ======` is parsed by `extractKubernetesFields()`.
- `argocd app manifests` output is split on `"\n---"` into `K8sManifest` values that keep both the
  raw YAML and an `unstructured.Unstructured` decode.
- `parseArgoCDVersion()` reads the `argocd:` / `argocd-server:` lines and trims the `+sha` suffix.

### App-in-any-namespace (`--app-namespace`)

`argocd app diff` has accepted `--app-namespace` since v2.5.0 (below `minVersion`), so
`diffApplication()` always passes it. `argocd app manifests` only gained it in v3.5.0
(argoproj/argo-cd#27942) — since operators can pin an older CLI via `ARGOCD_CLI_CMD_NAME`,
`getApplicationManifests()` gates the flag behind `supportsManifestsAppNamespace()`, which lazily
resolves `argocd version --client` (client-only, **no server round-trip** — not a substitute for
`ConnectivityCheck()`) and caches a successful result process-wide via `cachedSupportsManifestsAppNamespace`
(a failed lookup is *not* cached, so it's retried on the next call). If the pinned CLI is `<3.5.0`,
the flag is omitted entirely and app-of-apps discovery falls back to the CLI's implicit default
namespace — an old CLI can't find the children of a parent outside that namespace. Both false
branches of `supportsManifestsAppNamespace()` (version undetectable, version too old) call
`config.AddNotice()`, so the PR comment tells the reader a pinned CLI is why children are missing,
rather than leaving them to read it off an unrelated ArgoCD error. They call it through `addNotice`,
a second package-level seam: tests swap it to capture only their own call's notices, because
`config.Notices()` reads a process-wide list that tests in this package cannot clear.

## Matching applications to a change

`appKey(namespace, name)` builds a `namespace/name` composite key, used everywhere Applications are
looked up by name: `appListToMap()`, the wave-3 multi-source dedup list (`multiSrcAppKeysDiffed`),
and matching manifest-derived Applications back to the changed resources that named them
(`argoAppsWithChanges()`). Name alone stopped being unique once app-in-any-namespace is enabled —
`argocd app list` then spans namespaces, so two apps named the same in different namespaces would
otherwise collide and diff the wrong one.

`GetApplicationChanges(ctx, eventInfo)` is the one entry point `process_event` calls. It:

1. Lists all applications (`argocd app list -o json`).
2. Filters to single-source apps matching the event (`filterApplications(..., multiSource=false)`)
   and diffs each one through a bounded worker pool (wave 1). Any diff that turns up nested
   `argoproj.io/Application` resources (**app-of-apps**) queues those nested apps rather than
   diffing them inline.
3. Diffs all queued nested apps, flattened across every parent, through the same bounded pool
   (wave 2), via `getMultiSrcAppChanges()`.
4. Filters again with `multiSource=true` and diffs anything not already covered, again through the
   pool (wave 3).

Each wave runs to completion (all its goroutines finish) before the next starts, so at most
`maxWorkers()` (`ARGO_DIFF_MAX_WORKERS`, default `4`, capped at `32`) `argocd` CLI calls are ever in
flight at once for one event — see `concurrency.go`. Overlapping events each get their own limit. Each wave's results are written into a
pre-sized, index-addressed slice (one slot per app/job) so the merge back into `appResList` is
deterministic regardless of which worker finishes first. Wave 2 (nested apps) itself runs as one
flattened, pool-bounded batch across every parent rather than per-parent — but each `nestedJob`
carries the `parentIdx` of the wave-1 app that queued it, and `GetApplicationChanges()` walks
wave 1 and wave 2's results together afterward to append each parent's nested-app entries
immediately after its own, so both `appResList` and `notDiffed` still read "parent, its nested
apps, next parent, ..." — the same order the old sequential loop produced. This single merge loop
drives both slices together on purpose: an earlier version merged `appResList` this way but still
built `notDiffed` as "all wave-1 skips, then all wave-2 skips," which only reads as flat
mis-ordering when a later top-level app is skipped outright (deadline already passed) while an
earlier parent's nested child is also skipped — the common case of one parent's own skip next to
another parent's skip happens to coincide either way.
`TestGetApplicationChangesNestedAppsGroupedWithParent` covers the `appResList` side: multiple
parents with nested apps, diffed concurrently with artificial jitter, must still come back grouped.
`TestGetApplicationChangesNotDiffedGroupedWithParent` covers the `notDiffed` side with the
deadline-ordering scenario above. A wave-2 (nested app) diff error while `ctx` still has time left
sets `WarnStr` and is appended to `appResList`, like wave 1 and wave 3, so it fails the run
(`process_event` counts it as an error). Earlier versions silently dropped it (fixed alongside the
missing-namespace fix below).

The exception is `errUnsupportedSourceChange`, which `getMultiSrcAppChanges()` returns (via
`unsupportedSourceChangeError`, whose message is only the reason) for its deliberate refusals
(source count or URL changing, no sources). That is a limitation, not a failure:
`processNestedJob()` logs it at Info, sets no `WarnStr`, and returns `diffJobResult.parentNotice`
instead (eg: "argo-diff can't diff <child>: number of sources changing: 1 -> 2"). A child's own `NoticeStr` would be dropped by
`process_event` (no changed resources), so the wave-2 merge in `GetApplicationChanges()` appends
each `parentNotice` to its parent's `NoticeStr` (blank-line separated, after any existing notice)
before copying the parent into `appResList`. That merge runs after the pools drain, so it is
sequential.

**Nested Applications rendered without `metadata.namespace`.** Charts usually omit it, and ArgoCD
places the child in the parent's `spec.destination.namespace` at sync time. `argoAppsWithChanges()`
therefore fills an empty namespace in from the parent's destination namespace (passed in by
`processTopLevelApp()`; `ApplicationSpec.Destination` exists for this). If that is empty, or no
changed Application of that name lives there, it falls back to the namespace in the `argocd app
diff` header of the changed `argoproj.io/Application` with the same name, usable only when exactly
one such resource changed. A name with no changed Application at all is simply unchanged. A child that still can't be resolved is skipped with a Warn log and its name is returned
as the extra `skipped` value; `processTopLevelApp()` turns that into an advisory `NoticeStr` on the
parent ("Could not resolve the namespace of rendered Application(s) named ..."), which `process_event` renders above the parent's
diffs without failing the run. It is exclusive with the enumeration-error notice, since that path
returns early. The resolved namespace is set on the returned `Application`, which `appLookup` needs
for its key. Manifests that carry a namespace are matched exactly as before.

Matching rules worth knowing:

- `gitRepoMatch()` matches `<host>/owner/repo[.git]` (and the scp-style `<host>:owner/repo`) by
  suffix for every host of **the event's provider** (`EventInfo.Provider`, `""` meaning `github`),
  then falls back to a **host-agnostic, case-insensitive** `/owner/repo` or `:owner/repo` suffix
  match for GitHub Enterprise, CodeConnections, mirrors, etc. `repoHosts` is a map from provider
  name to hosts, defaulting to `github` → `github.com`; `cmd/main.go` calls
  `SetRepoHosts(name, hosts)` at startup for each enabled provider (an empty list is ignored).
  `process_event` sets `EventInfo.Provider` to the provider that handles the event. Scoping the
  exact match per provider means a GitHub PR on `acme/app` never matches a mirror at
  `gitlab.com/acme/app` exactly, and vice versa (review on #360). The fallback is
  disabled by `ARGO_DIFF_DISABLE_NON_GITHUB_REPO_MATCH=true` — despite its name, that leaves the
  event's provider's hosts matching, not just `github.com`. **With the fallback on, a change still
  matches a same-named repo on any host**, the other provider's included: that is what the fallback
  is for. The name is kept for
  compatibility (decided in #160 PR 1.6). The fallback never applies to Helm chart/OCI sources
  (`source.chart != ""`), which are not git remotes.
- `checkSource()` compares the PR's base ref against the source's `targetRevision`, normalizing
  `refs/heads/x` → `x` (`normalizeBranchRef`). `targetRevision: HEAD` means "the repo default
  branch". For pushes (no base ref) it filters out auto-sync apps. `ARGO_DIFF_SKIP_REF_CHECK=true`
  bypasses all of this — the k3s e2e test relies on it.
- `filterApplications()` **breaks after the first matching source**. A multi-source app in a
  monorepo commonly matches twice (chart source + values source); all matching source positions are
  passed to one `argocd app diff --revisions ... --source-positions ...` call, so appending the app
  twice just doubles the CLI calls (fixed in 608c9d2 — don't reintroduce).
- `FilterApplicationsByPath()` then applies `argocd.argoproj.io/manifest-generate-paths`. No
  annotation, or `/`, means "always include". Relative patterns are joined with `source.path`,
  absolute ones are repo-root relative; glob patterns (`*?[`) go through `filepath.Match`, plain
  ones are treated as directory prefixes.

`listAndMatchApplications(ctx, eventInfo)` is the shared helper behind both
`GetApplicationChanges()` and `HasMatchingApplications()`: it calls `listApplications` once and
runs both `filterApplications()` passes (single-source, then multi-source), returning the raw
item slice and the two filtered sets. Both entry points delegate to it, so the matching logic
cannot drift between them. An empty app list is returned as `(items, nil, nil, nil)` — callers
decide what that means (error for `GetApplicationChanges`, unmatched for `HasMatchingApplications`).

`HasMatchingApplications(ctx, eventInfo)` answers "does anything match" without diffing. A
`false` here guarantees `GetApplicationChanges()` would return an empty `appResList` and no
error, since nested app-of-apps jobs (the only matches this doesn't see directly) are only ever
queued by an already-matching parent app. It's the cheap pre-check behind
`ARGO_DIFF_REQUIRE_APP_MATCH` in `internal/process_event` — see that package's `context.md`.

## Timeouts and partial results

`GetApplicationChanges()` returns `([]ApplicationResourcesWithChanges, notDiffed []string, error)`.
When `ctx` expires it **stops issuing diffs** rather than firing calls that can only fail, and
records the skipped application names in `notDiffed` so the caller can report an honest partial
result. A diff error while `ctx.Err() != nil` is attributed to the deadline, not to the
application. When the deadline hits while enumerating an app-of-apps' children, a single
`"nested apps of <name>"` entry is recorded — without it the run would look complete while every
nested diff was missing.

## Fatal vs advisory problems

`ApplicationResourcesWithChanges` carries two problem strings, and they are not interchangeable:

- **`WarnStr` — fatal.** The application's own diff failed, so `ChangedResources` is untrustworthy.
  `process_event` suppresses the app's diffs, counts it as an error, and fails the run.
- **`NoticeStr` — advisory.** The diff succeeded and `ChangedResources` is good, but something
  alongside it degraded. `process_event` renders it above the app's diffs and the run still
  succeeds.

The one producer today is `processTopLevelApp()`: when `argoAppsWithChanges()` fails while `ctx`
still has time left, the parent's own diff is already in `res.diffResult`, but its app-of-apps
children are gone. Note **which** children: `argoAppsWithChanges()` returns `nil` early when it
finds no changed `argoproj.io/Application` resources, so its only error path is reached *after*
confirming there are children with changes. The notice therefore says their diffs are missing from
the comment — "couldn't discover them" on its own reads as "there were none".

That is `NoticeStr`, not `notDiffed` (which reporting renders as "argo-diff ran out of time" and
turns into a `*callerErr`) and not `WarnStr` (which would throw away the diff that did work).
`res.diffResult` points at the same local `appResChanges`, so setting the field after the pointer
is taken is enough. The `ctx.Err() != nil` half of that branch is
unchanged and still uses `notDiffed`.

`minVersion` is `2.12.0`; `ConnectivityCheck()` fails if either the client or server is older.

## Tests

`argocd_testdata/` holds two kinds of fixtures:

- `output-argocd-*` — captured stdout from the CLI (the ones actually in use).
- `payload-GET-*.json` — leftovers from the pre-CLI HTTP API era; most are referenced only from
  commented-out constants in `helper_test.go`. `payload-GET-applications-brief.json` is still used.

`getMockedArgoCdCli()` (in `argocd_list_test.go`) builds a stub from a fixture file; tests swap
`execArgoCdCli` and restore it with `defer`. `makeExitError()` (in `argocd_client_test.go`)
produces a genuine `*exec.ExitError` with exit code 1 for the diff-parsing tests.

The pool-behavior tests in `helper_test.go` (`TestGetApplicationChangesConcurrencyBound`,
`TestGetApplicationChangesOrderStable`, `TestGetApplicationChangesNestedAppsGroupedWithParent`,
`TestGetApplicationChangesNotDiffedGroupedWithParent`) don't use a fixture file — `buildTestApps()`
builds `[]Application` values in Go and
`json.Marshal`s them into the mocked `argocd app list` response, since the number of apps needs to
vary with the test. `TestGetApplicationChangesConcurrencyBound` asserts observed max concurrency is
`>1` and `<=` the configured limit rather than exactly equal, since an exact count can under-report
on a loaded CI runner. `TestGetApplicationChangesNestedAppDiscoveryFailureSetsNotice` is the
`NoticeStr` counterpart to `TestGetApplicationChangesOutOfTimeEnumeratingNestedApps`: same
nested-app enumeration failure, but
with time left on `ctx`, so it must set `NoticeStr`, keep the parent's `ChangedResources`, and leave
`notDiffed` empty. `TestGetApplicationChangesOutOfTime` and
`TestGetApplicationChangesOutOfTimeEnumeratingNestedApps` set `ARGO_DIFF_MAX_WORKERS=1` so wave 1
runs one app at a time — the second test's mock relies on strict ordering, since it calls the
test's own `cancel()` from inside the diff callback to simulate the deadline landing mid-run.
