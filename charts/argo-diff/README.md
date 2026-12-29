# Argo Diff

Helm chart for Argo-Diff

![Version: 3.4.3](https://img.shields.io/badge/Version-3.4.3-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: 3.4.3](https://img.shields.io/badge/AppVersion-3.4.3-informational?style=flat-square)

## Extended Description

The Argo Diff chart provides a method of comparing the generated manifests in a PR to the manifests that are currently deployed in the cluster. Then argo diff comments on the PR with any changes to ensure that the PR is not introducing any unexpected changes.

## Installing the Chart

To install the chart with the release name `my-release`:

```console
$ helm install my-release oci://ghcr.io/vince-riv/chart/argo-diff
```

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| argocdCli | object | `{"image":{"pullPolicy":"IfNotPresent","registry":"quay.io","repository":"argoproj/argocd","tag":""},"volumeSizeLimit":"2Gi"}` | Pin the version of the argocd CLI argo-diff runs, independent of the argo-diff image. |
| argocdCli.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy for the argocd CLI initContainer |
| argocdCli.image.registry | string | `"quay.io"` | Registry hosting the ArgoCD image the argocd CLI is copied from |
| argocdCli.image.repository | string | `"argoproj/argocd"` | Repository of the ArgoCD image the argocd CLI is copied from |
| argocdCli.image.tag | string | `""` | Tag of the ArgoCD image to copy the argocd CLI binary from; this is how you pin the version of the argocd CLI argo-diff runs (eg: "v3.4.6", or "v3.4.6@sha256:..." to also pin the digest). When set, an initContainer copies the argocd binary out of that image into a shared emptyDir volume and argo-diff is pointed at it via ARGOCD_CLI_CMD_NAME. When empty, argo-diff uses the argocd binary baked into its own image. |
| argocdCli.volumeSizeLimit | string | `"2Gi"` | Max size of the emptyDir volume the argocd CLI binary is copied into |
| command[0] | string | `"/app/argo-diff"` |  |
| config.argocd.appDiffOpts | string | `""` | Extra flags appended to every `argocd app diff` command (eg: `--server-side-diff-concurrency=1`). Populates ARGOCD_APP_DIFF_OPTS. Flags argo-diff sets itself (including global ones such as `--server`), `--header`, flags that change the exit code or diff source, and words that are not flags are rejected at startup |
| config.argocd.authToken | string | `""` | REQUIRED (if secret.create): Bearer token for ArgoCD (value passed to `--auth-token`); Populates ARGOCD_AUTH_TOKEN |
| config.argocd.grpcWeb | string | `""` | "true" if `--grpc-web` is needed to pass to argocd cli |
| config.argocd.grpcWebRoot | string | `""` | Value of `--grpc-web-root-path` for argocd cli, if needed |
| config.argocd.serverAddr | string | `""` | REQUIRED: hostname and/or port of the ArgoCD server (eg: argocd.domain.tld or argocd.domain.tld:8080) |
| config.argocd.serverInsecure | string | `""` | "true" disable TLS verification when communicating to the ArgoCD server; sets `--insecure` flag for argocd cli |
| config.argocd.serverPlainText | string | `""` | "true" disable TLS negotiation (ie: set to true when the ArgoCD server does not have TLS/SSL); sets `--plaintext` flag for argocd cli |
| config.argocd.uiBaseURL | string | `""` | The base URL of the ArgoCD UI. Used for link generation in comments |
| config.commentCollapse | string | `""` | Whether the collapsible sections in a Pull Request comment start open: "expanded" (default), "collapsed", or "auto". "auto" folds ignorable resources (see commentCollapseIgnorable), or applies the count thresholds when that is false |
| config.commentCollapseAppCount | string | `""` | In "auto" collapse mode with commentCollapseIgnorable false, the application count above which each application's own block starts folded. Must be positive. Defaults to 3 |
| config.commentCollapseIgnorable | string | unset (true) | In "auto" collapse mode, fold resource diffs whose every changed line matches an ignorable regex, instead of applying the count thresholds. Defaults to true; set false for the count thresholds. Has no effect outside "auto" mode |
| config.commentCollapseIgnorableExcludeKinds | string | unset (`argoproj.io/*`) | API groups and kinds that never fold, as `group/Kind`, `group/*` or `Kind` (core group). A list replaces the default `argoproj.io/*`; `[]` excludes nothing |
| config.commentCollapseIgnorableRegexes | string | unset (built-in defaults) | RE2 regexes (a list) that mark a changed diff line ignorable. A list replaces the built-in defaults (Helm chart and app version labels); `[]` means no global regexes, so only applications with the `argo-diff.vince-riv.io/collapse-ignorable-regexes` annotation fold anything |
| config.commentCollapseResourceCount | string | `""` | In "auto" collapse mode with commentCollapseIgnorable false, the count of changed resources within an application above which that application's resource (diff) blocks start folded - not the application's own block, which commentCollapseAppCount governs. Must be positive. Defaults to 5 |
| config.commentIndexCount | string | `""` | When to render the summary index table above the diffs: -1 always, 0 never, any other number is the application count at which it starts. Defaults to 2 |
| config.commentLineMaxChars | string | `""` | Any individual line in Pull Request comments by argo-diff longer than this are truncated. Defaults to 175 |
| config.commentMaxChars | string | `""` | Maximum size of a single Pull Request comment, in bytes. Defaults to (and cannot exceed) GitHub's 262144 byte limit |
| config.commentNotice | string | `""` | Advisory text rendered as a note at the top of the Pull Request comment. Separate several notices with "|" |
| config.commentPreamble | string | `""` | String/markdown prefixed to comments. Try to keep to 150 chars or less in length. Defaults to the value of contextStr |
| config.configMapAnnotations | object | `{}` |  |
| config.configMapCreate | bool | `true` | Have Helm create ConfigMap from values. If disabled, a ConfigMap named by config.configMapName must already exist, because the Deployment always references it |
| config.configMapName | string | `""` | Name of ConfigMap of environment variables. Defaults to the chart fullname with an `-env` suffix (eg: `my-release-argo-diff-env`) |
| config.contextStr | string | `""` | Unique identifier of argo-diff instance. Use when deploying multiple instances (eg: one per cluster). Recommended to be a brief cluster nickname |
| config.github.application.id | string | `""` | GitHub Application Id. Ignored if config.github.auth.token (or GITHUB_TOKEN / GITHUB_PERSONAL_ACCESS_TOKEN) is set |
| config.github.application.installationId | string | `""` | GitHub App Installation Id. Ignored if config.github.auth.token (or GITHUB_TOKEN / GITHUB_PERSONAL_ACCESS_TOKEN) is set |
| config.github.application.privateKey | string | `""` | Value of Github application private key (contents of downloaded .pem file); Ignored if config.github.auth.token (or GITHUB_TOKEN / GITHUB_PERSONAL_ACCESS_TOKEN) is set |
| config.github.auth.token | string | `""` | Value of Github Personal Access Token. Populates GITHUB_TOKEN |
| config.github.webhook.sharedSecret | string | `""` | Shared secret key for Github webhook events |
| config.maxWorkers | string | `""` | Max number of ArgoCD applications diffed concurrently for each event (capped at 32). Defaults to 4 |
| deployment.affinity | object | `{}` |  |
| deployment.annotations | object | `{}` |  |
| deployment.containerPort | int | `8080` | Port argo-diff listens on in the container; the probes and the Service target it. This does not change the port argo-diff listens on: set it only to match a `--port` in `command` |
| deployment.env | list | `[]` | Additional environment variables for the argo-diff container. An entry with the same name as a chart-managed variable (LOG_LEVEL, ARGOCD_CLI_CMD_NAME) overrides it. Raw core/v1 EnvVar entries, so valueFrom (secretKeyRef, configMapKeyRef, fieldRef) is also supported. |
| deployment.envFrom | list | `[]` | Additional envFrom sources for the argo-diff container, appended after the chart's own ConfigMap/Secret refs, so these win on key collisions against those two sources. This cannot override LOG_LEVEL or ARGOCD_CLI_CMD_NAME: Kubernetes always resolves envFrom before the container's env: entries, so those two always win regardless of envFrom order — use deployment.env for that. Raw core/v1 EnvFromSource entries. Note: the pod's checksum/config and checksum/secret annotations only hash the chart's own configmap.yaml/secret.yaml, so a change to a ConfigMap/Secret referenced here does not by itself trigger a rollout. |
| deployment.livenessProbe | object | `{"httpGet":{"path":"/healthz","port":"http"},"initialDelaySeconds":2,"periodSeconds":10}` | Configuration for liveness check. (See https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/) |
| deployment.nodeSelector | object | `{}` |  |
| deployment.podAnnotations | object | `{}` |  |
| deployment.podSecurityContext | object | `{}` |  |
| deployment.readinessProbe | object | `{"httpGet":{"path":"/healthz","port":"http"},"initialDelaySeconds":2,"periodSeconds":10}` | Configuration for readiness check. (See https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/) |
| deployment.replicas | int | `1` | Number of argo-diff pods. Keep at 1: replicas do not coordinate, so more than one can post duplicate comments on a pull request |
| deployment.resources | object | `{}` | Resources of the argo-diff container. Memory use grows with the number of ArgoCD applications; see "Replicas and sizing" in the argo-diff README |
| deployment.revisionHistoryLimit | int | `5` |  |
| deployment.securityContext | object | `{}` |  |
| deployment.startupProbe | object | `{"failureThreshold":10,"httpGet":{"path":"/healthz","port":"http"},"periodSeconds":2}` | Configuration for startup check. (See https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/) |
| deployment.strategy | object | `{}` | Rollout strategy for the Deployment (See https://kubernetes.io/docs/concepts/workloads/controllers/deployment/#strategy). Defaults to Kubernetes' own default (RollingUpdate, 25% maxSurge/maxUnavailable) when left empty |
| deployment.tolerations | list | `[]` |  |
| deployment.volumeMounts | list | `[]` | Additional volumeMounts on the output Deployment definition. |
| deployment.volumes | list | `[]` | Additional volumes on the output Deployment definition. |
| fullnameOverride | string | `""` |  |
| image.pullPolicy | string | `"IfNotPresent"` |  |
| image.repository | string | `"ghcr.io/vince-riv/argo-diff"` |  |
| image.tag | string | `""` |  |
| imagePullSecrets | list | `[]` |  |
| ingress.annotations | object | `{}` |  |
| ingress.className | string | `""` |  |
| ingress.enabled | bool | `false` |  |
| ingress.hosts[0].host | string | `"chart-example.local"` |  |
| ingress.hosts[0].paths[0].path | string | `"/"` |  |
| ingress.hosts[0].paths[0].pathType | string | `"ImplementationSpecific"` |  |
| ingress.tls | list | `[]` |  |
| labels | object | `{}` | Common labels to apply to resources |
| logLevel | string | `"info"` | Log level of argo-diff: trace, debug, info, warn, error, fatal or panic. Populates LOG_LEVEL |
| nameOverride | string | `""` |  |
| namespaceOverride | string | `""` |  |
| podDisruptionBudget.annotations | object | `{}` | Annotations to add to the PodDisruptionBudget |
| podDisruptionBudget.enabled | bool | `false` | Create a PodDisruptionBudget |
| podDisruptionBudget.maxUnavailable | string | `""` | Maximum number/percentage of pods that can be unavailable. Mutually exclusive with minAvailable |
| podDisruptionBudget.minAvailable | string | `""` | Minimum number/percentage of pods that must remain available. Mutually exclusive with maxUnavailable |
| podDisruptionBudget.unhealthyPodEvictionPolicy | string | `""` | Eviction policy for unhealthy pods (IfHealthyBudget or AlwaysAllow). Requires Kubernetes 1.27+ |
| secret.annotations | object | `{}` |  |
| secret.create | bool | `true` | Have Helm create Secret from values. If disabled, a Secret named by secret.name must already exist, because the Deployment always references it |
| secret.name | string | `""` | Override the name of the secret passed to deployment's envFrom. Defaults to the chart fullname with an `-env` suffix (eg: `my-release-argo-diff-env`). Should contain the following keys ARGOCD_AUTH_TOKEN, GITHUB_WEBHOOK_SECRET, and one of GITHUB_TOKEN, GITHUB_PERSONAL_ACCESS_TOKEN or GITHUB_APP_PRIVATE_KEY |
| service.annotations | object | `{}` |  |
| service.port | int | `8080` | Port the Service listens on. It forwards to deployment.containerPort |
| service.type | string | `"ClusterIP"` |  |
| serviceAccount.annotations | object | `{}` |  |
| serviceAccount.automount | bool | `true` |  |
| serviceAccount.create | bool | `true` |  |
| serviceAccount.name | string | `""` |  |

## Aids to navigation

- `templates/` contains all of the templates that are rendered by this chart.
  Note that files starting with `_` are not used to generate output directly,
  but the constructs therein are accessible by other template files (handy for
  reusable template fragments).
- `values.yaml` contains the default configuration parameters for the chart.
  This is also where we document configuration options for end users. Be sure to
  read https://helm.sh/docs/chart_best_practices/values/ before editing this
  file.

## Bootstrap yourself on Helm

- https://helm.sh/docs/intro/quickstart/
- http://masterminds.github.io/sprig/
- https://helm.sh/docs/chart_best_practices
- https://helm.sh/docs/chart_template_guide/data_types/
- https://json-schema.org/understanding-json-schema/
- https://go101.org/article/101.html (not required, but a handy reference for Go
  idioms that bleed through)

## Run Unittests

### Pre-Requisites

- helm
- https://github.com/helm-unittest/helm-unittest/tree/main

### Running Tests

1. `helm unittest .`

----------------------------------------------
Autogenerated from chart metadata using [helm-docs v1.14.2](https://github.com/norwoodj/helm-docs/releases/v1.14.2)
