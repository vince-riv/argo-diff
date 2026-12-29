# charts/

Two Helm charts with very different purposes:

| Chart | Purpose |
| ----- | ------- |
| `argo-diff/` | The published chart for running argo-diff as a webhook receiver |
| `test-basic-deployment/` | A fixture chart deployed by the k3s e2e test — never released |

## charts/argo-diff

Templates render a Deployment (with `/healthz` liveness, readiness, and startup probes), Service,
optional Ingress, ServiceAccount, and — when enabled — the ConfigMap, Secret, and PodDisruptionBudget.
The Deployment consumes the ConfigMap/Secret via `envFrom` and annotates the pod with
`checksum/config` / `checksum/secret` so a config change triggers a rollout.

The container port named `http` is `deployment.containerPort`, default 8080, argo-diff's default listen
port; the probes and the Service's `targetPort` refer to it by name. It does not change the listen port,
so it must match any `--port` in `command`. `service.port` only sets the Service's own port.

`deployment.strategy` overrides the Deployment's rollout strategy; left empty (the default), the
Deployment omits the field and Kubernetes applies its own default (RollingUpdate, 25%/25%).

`templates/pdb.yaml` (`podDisruptionBudget.enabled`) hard-fails the template render — via Helm's
`fail`, not a Kubernetes-side error — in two cases: `minAvailable`/`maxUnavailable` both set
(Kubernetes itself rejects a PDB spec with both fields populated), and at
`deployment.replicas == 1` only when the given `minAvailable`/`maxUnavailable` would actually
deadlock a node drain (`minAvailable >= 1`, or `maxUnavailable: 0`) — the harmless default
(`maxUnavailable: 1`) still renders. Compare `minAvailable`/`maxUnavailable` as strings, not as
Helm truthiness — Go templates treat `0` as falsy, so a bare truthiness check silently drops
`maxUnavailable: 0` / `minAvailable: 0`.

The `replicas == 1` guard also has to handle percentages. Kubernetes scales a percentage against
the replica count and rounds *up*, so at one replica every non-zero percentage collapses to `1` and
behaves like the integer — `minAvailable: 50%` deadlocks, `maxUnavailable: 50%` does not. Only an
explicit zero differs, so the guard strips a trailing `%` and treats `"0"` and `"0%"` alike. Above
one replica percentages are left to Kubernetes; the guard does not run.

Configuration split:

- **ConfigMap** (`config.configMapCreate`): non-sensitive vars — `ARGOCD_SERVER_ADDR`, `ARGOCD_APP_DIFF_OPTS`,
  `ARGOCD_GRPC_WEB*`, `ARGOCD_SERVER_INSECURE`, `ARGOCD_SERVER_PLAINTEXT`, `ARGOCD_UI_BASE_URL`,
  `ARGO_DIFF_COMMENT_PREAMBLE`, `ARGO_DIFF_COMMENT_NOTICE`, `ARGO_DIFF_COMMENT_COLLAPSE`,
  `ARGO_DIFF_COMMENT_COLLAPSE_APP_COUNT`, `ARGO_DIFF_COMMENT_COLLAPSE_RESOURCE_COUNT`,
  `ARGO_DIFF_COMMENT_COLLAPSE_IGNORABLE`, `ARGO_DIFF_COMMENT_COLLAPSE_IGNORABLE_REGEXES`,
  `ARGO_DIFF_COMMENT_COLLAPSE_IGNORABLE_EXCLUDE_KINDS`,
  `ARGO_DIFF_COMMENT_INDEX_COUNT`, `ARGO_DIFF_COMMENT_MAX_CHARS`, `ARGO_DIFF_MAX_WORKERS`,
  `ARGO_DIFF_CONTEXT_STR`, `COMMENT_LINE_MAX_CHARS`, `GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID`.

  `config.commentIndexCount` is the one key `templates/configmap.yaml` does **not** emit with a
  plain `{{- with }}`: `0` is meaningful for it ("never render the index") and `with`/`or` treat a
  numeric `0` as unset, so the template normalizes it to a string first.

  The three `commentCollapseIgnorable*` keys are normalized the same way, and default to unset
  (`~`), not `""` or `[]`, because the chart must tell "unset" from "explicit empty".
  `commentCollapseIgnorable` is a boolean that must survive `false` (`with`/`or` would drop it and
  the operator would silently get the default `true`). The two list keys render `"[]"` when set to an
  empty list (the argo-diff "explicit empty" sentinel), otherwise the regexes joined with `\n` and the
  kinds joined with `,`. The `data:` gate in `templates/configmap.yaml` tests the normalized strings.

  Every numeric key goes through the `argo-diff.number` helper (`templates/_helpers.tpl`) before `quote`:
  Helm reads an unquoted number in a values file as a float, and `quote` prints one of a million or more
  as `1.234567e+06`. Use the helper for any new numeric key.
- **Secret** (`secret.create`): `ARGOCD_AUTH_TOKEN`, `GITHUB_TOKEN`, `GITHUB_APP_PRIVATE_KEY`,
  `GITHUB_WEBHOOK_SECRET`.

Set `configMapCreate: false` / `secret.create: false` to manage those objects yourself and point at
them with `config.configMapName` / `secret.name`.

**Not every argo-diff env var has a typed values key** — `ARGO_DIFF_TIMEOUT` and
`ARGO_DIFF_DISABLE_NON_GITHUB_REPO_MATCH`, for example, have none. Adding one means touching
`values.yaml` (with its `# key -- description` comment for helm-docs), `templates/configmap.yaml`,
`tests/configmap_test.yaml`, and the README table — so most new variables don't get one. Instead,
`deployment.env` (raw `core/v1` `EnvVar` entries) and `deployment.envFrom` (raw `core/v1`
`EnvFromSource` entries) in `templates/deployment.yaml` pass straight through to the container spec.
`deployment.env` entries merge with the chart's own (`LOG_LEVEL`, and `ARGOCD_CLI_CMD_NAME` when
`argocdCli.image.tag` is set) by name, in the `argo-diff.env` helper (`templates/_helpers.tpl`): a
same-named entry replaces the chart's rather than rendering twice, since Kubernetes rejects a
container spec with two `env` entries sharing a name under server-side apply. The merge maps both
sides to name -> value first (a plain scalar for the chart defaults and for a `value:` entry, or the
entry minus `name` for a `valueFrom:` entry) before calling `merge`, so a `deployment.env` override
that switches a default from `value` to `valueFrom` can't have the default's `value` field survive
alongside it — Helm's `merge`/`mergeOverwrite` deep-merge nested maps, so keeping the chart defaults
as plain scalars (not `{value: ...}` maps) avoids that leak by type mismatch instead of by name.
The rendered list is sorted alphabetically by name, not append order.
`deployment.envFrom` entries are appended after the chart's own ConfigMap/Secret refs and win on key
collisions against those two — but never against `LOG_LEVEL`/`ARGOCD_CLI_CMD_NAME`, since Kubernetes
always resolves every `envFrom` source before applying the container's own `env:` entries; only
`deployment.env` can override those. This is the escape hatch for everything the typed `config.*`
keys don't cover, and it also lets an operator layer extra ConfigMaps/Secrets on top of the
chart-managed one — something `config.configMapCreate: false` cannot do, since that gives up every
typed `config.*` key at once. One gap: the pod's `checksum/config` / `checksum/secret` annotations
only hash the chart's own `configmap.yaml` / `secret.yaml`, so a change to a ConfigMap or Secret
referenced through `deployment.envFrom` does not by itself trigger a rollout.

### Pinning the argocd CLI version (`argocdCli.*`)

`ARGOCD_CLI_CMD_NAME` (see `internal/argocd/context.md`) lets argo-diff run an `argocd` binary other
than the one baked into the image, but the chart previously had no way to reach it. `argocdCli.*`
values fill that gap: when `argocdCli.image.tag` is set, `templates/deployment.yaml` adds an
`initContainer` that copies `/usr/local/bin/argocd` out of the given ArgoCD image
(`argocdCli.image.registry`/`repository`/`tag`) into a shared `emptyDir` volume (sized by
`argocdCli.volumeSizeLimit`, default `2Gi`), mounted read-only into the `argo-diff` container at
`/argocd-cli`. `ARGOCD_CLI_CMD_NAME` is set to `/argocd-cli/argocd` in that case, overriding any
value supplied via `envFrom`. When `argocdCli.image.tag` is empty (the default), none of this
renders and the deployment is unchanged — argo-diff uses the argocd binary baked in at build time.
`argocdCli.image.tag` also accepts a digest suffix (`v3.4.6@sha256:...`) since there is no separate
digest key.

### Versioning

`version` and `appVersion` in `Chart.yaml` are bumped together by `scripts/prep-release.sh`, which
also regenerates `README.md`. Publishing is driven by a `chart-X.Y.Z` tag
(`.github/workflows/chart-releaser.yml`), which verifies the tag matches `Chart.yaml` and pushes the
chart to `oci://ghcr.io/vince-riv/chart/argo-diff`.

### README

`README.md` is **generated** — never edit it by hand. It comes from `README.md.gotmpl` plus the
`# key -- description` comments in `values.yaml`, via `helm-docs --chart-search-root=charts`.

Put CLI flags in those comments in backticks. The `helm-docs` regex is greedy: a bare ` --flag` on the
`# key --` line is taken as the separator, and the key's description silently renders blank.

### Tests

`tests/*.yaml` are [helm-unittest](https://github.com/helm-unittest/helm-unittest) suites, run in CI
by `.github/workflows/helm.yml` (which also runs `helm lint`). Locally: `helm unittest .` from the
chart directory. `tests/__snapshot__/` exists for snapshot assertions but is currently empty.

`.debug/` is gitignored scratch output (`.gitignore` ignores `.debug`), typically from
`helm template --output-dir`.

## charts/test-basic-deployment

Pinned at version `0.0.0` and deliberately not published. It renders a namespace, deployment,
configmap, secret, serviceaccount, clusterrole, and clusterrolebinding, and is referenced by
`test/argocd-applications/helm-deployment-app.yaml` as a multi-source ArgoCD application (chart from
this repo, values from `test/helm-deployment.values.yaml`). Changing it changes what the k3s
end-to-end test diffs — see `test/context.md`.
