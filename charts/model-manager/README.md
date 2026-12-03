# model-manager Helm chart

Deploys the real model-manager controller, a ServiceAccount, generated ClusterRole,
ClusterRoleBinding, and all three complete generated CRDs (ModelArtifact,
ModelDeploy, ModelTest). Kubernetes **1.29+** with **SidecarContainers enabled**
(native sidecars), and Helm 3 or 4 are required.
Chart version **0.1.0**, appVersion **dev**: this is not a published application
release and does not imply that images or tags already exist.

## Install

Build and push both controller and tool images first. Obtain their real registry
manifest/index digests from the build output or registry. The default repositories
are `ghcr.io/kcrow-io/model-manager` and `ghcr.io/kcrow-io/model-manager-tool`, matching the
existing image workflow's empty / `-tool` suffixes. Override repositories for forks
or private registries. There is deliberately no tag fallback or fabricated default
digest: **both digest values default to empty**, and rendering without them fails.

Run from the repository root, substituting real pushed digests:

```sh
export CONTROLLER_DIGEST='sha256:<real 64-character lowercase hex digest>'
export TOOL_DIGEST='sha256:<real 64-character lowercase hex digest>'
helm upgrade --install model-manager charts/model-manager \
  --namespace model-manager-system --create-namespace \
  --set-string image.digest="$CONTROLLER_DIGEST" \
  --set-string toolImage.digest="$TOOL_DIGEST" \
  --wait --timeout 5m
```

Templates require `sha256:` plus exactly 64 lowercase hexadecimal characters and
repository names without tags or embedded digests. The rendered controller image
and `--tool-image` argument are always `name@sha256:digest`. Validation checks
**syntax, not registry existence**. The controller also validates the immutable
tool reference on startup; passing a syntactically valid nonexistent digest does
not make a tool image usable. Use images built from the same source revision.

The release namespace is used consistently by Deployment, ServiceAccount and the
ClusterRoleBinding subject; names include the namespace and release, with stable
hash truncation for long names. The chart does not create a Namespace itself.
The controller watches all namespaces and uses a fixed leader-election ID:
**install only one release per cluster**, not isolated releases per tenant.

## Configuration

| Value | Default / purpose |
| --- | --- |
| `image.repository`, `image.digest` | Controller repository above; digest required |
| `image.pullPolicy` | `IfNotPresent` |
| `toolImage.repository`, `toolImage.digest` | Tool repository above; digest required |
| `replicaCount` | `1`; keep leader election enabled when scaling |
| `leaderElect` | `true` |
| `imagePullSecrets` | `[]`; existing Secret references for the controller Pod only |
| `podSecurityContext` | Non-root UID 65532, RuntimeDefault seccomp |
| `securityContext` | Read-only root filesystem, no privilege escalation, drop ALL |
| `resources` | Requests 100m CPU / 128Mi; memory limit 512Mi |
| `nodeSelector`, `tolerations`, `affinity` | Empty; controller scheduling only |

Metrics are deliberately disabled (`--metrics-bind-address=0`) with no Service or
ServiceMonitor. Readiness `/readyz` and liveness `/healthz` use port 8081.
The controller needs its mounted ServiceAccount token to access the Kubernetes API.
Controller pull secrets and scheduling do **not** propagate to managed inference
Pods or tool Jobs. Configure workload scheduling through the custom resources;
for private tool images, ensure nodes can pull them using the current workload
image-pull configuration (this chart does not invent credential propagation).
No arbitrary extra arguments, hooks, webhooks, or sample workloads are installed.

## CRD and RBAC lifecycle

The chart's CRDs are byte-for-byte copies of generated config output, including
schemas, defaults, CEL validation, status subresources and printer columns. RBAC
is a complete copy of the generated role; the template reads its `rules` rather
than maintaining a second handwritten permission list.

After API types or RBAC markers change, regenerate the source manifests and sync:

```sh
make manifests
make chart-sync
make chart-check
make chart-package
```

The sync target should copy generated artifacts only:

```sh
cp config/crd/models.modelmanager.io_*.yaml charts/model-manager/crds/
cp config/rbac/role.yaml charts/model-manager/files/rbac.yaml
```

**Helm installs missing CRDs on initial install, but does not upgrade or delete
them.** Before upgrading the controller, review schema changes and apply the new
CRDs explicitly from the intended chart/source version:

```sh
kubectl apply --server-side -f charts/model-manager/crds/
# Then run helm upgrade with the real image digests as above.
```

Resolve any server-side apply ownership conflicts deliberately; do not blindly
add `--force-conflicts`. Never delete/recreate CRDs as an upgrade method: deletion
also deletes their custom resources. No CRD mutation hooks are used. Uninstalling
the release leaves CRDs and custom resources behind.

## Local render validation (no cluster)

The following commands need only Helm and run from the repository root:

```sh
helm lint charts/model-manager --strict --kube-version 1.29.0 \
  -f charts/model-manager/tests/render-values.yaml
helm template smoke charts/model-manager --namespace chart-check \
  --kube-version 1.29.0 --include-crds \
  -f charts/model-manager/tests/render-values.yaml
# Both commands below MUST fail (missing / malformed digest):
! helm template smoke charts/model-manager --kube-version 1.29.0
! helm template smoke charts/model-manager --kube-version 1.29.0 \
  -f charts/model-manager/tests/render-values.yaml \
  --set-string toolImage.digest=sha256:bad
```

The test values contain **synthetic, shape-valid digests only for lint/render**,
not real images. They are excluded from chart packages. Never use them to install
or claim deployment readiness. Plain `helm lint` without supplied digests is not a
valid check: Helm may report `required` warnings in lint mode; always use the fixture
for the successful lint check and `helm template` for negative cases.

`make chart-check` asserts generated CRD/RBAC synchronization,
release namespace propagation, Deployment ServiceAccount identity, ClusterRoleBinding
subject and roleRef identity, malformed/empty controller and tool digests, and the
1.29 baseline and rejection of 1.28. Render checks do not replace a real-cluster
rollout with real images.
