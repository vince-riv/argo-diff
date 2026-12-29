# docs/

Documentation assets. There is no generated site here — `README.md` at the repo root is the primary
documentation, and this directory holds what it references.

## img/

Screenshots embedded in `README.md`'s "Screenshots" section: a simple comment, a truncated long
line, an out-of-sync application, and a Helm application run via GitHub Actions. Replace them when
comment rendering changes visibly (`internal/comment/markdown.go`).

## k8s/

A worked example of deploying argo-diff with raw manifests + Kustomize, for people who don't want
the Helm chart. Not applied by any test or workflow — purely illustrative, but kept current.

| File | Notes |
| ---- | ----- |
| `kustomization.yaml` | Targets namespace `argocd`; `images[].newTag` is bumped by `scripts/prep-release.sh` |
| `deployment.yaml` | Sets non-sensitive env inline (`image: argo-diff:CHANGEME`, replaced by the kustomize image transform) |
| `env-secret.yaml` | A **SealedSecret** — encrypted, safe to commit |
| `service.yaml` | ClusterIP on 8080 |
| `traefik_ingressroute.yaml` | Traefik `IngressRoute` exposing `/webhook` |
| `gen-env-secret.sh` | Prompts for the secrets and pipes `kubectl create secret --dry-run` into `kubeseal --merge-into env-secret.yaml` |

When a configuration option changes, this directory is one of the surfaces that needs updating —
along with `README.md`, `action.yml`, and `charts/argo-diff/`.
