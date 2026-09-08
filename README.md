# llmservice-operator

A Kubernetes operator that turns "deploy this LLM, with these GPU and
autoscaling requirements" into a single custom resource — no
hand-written Deployment, Service, or KEDA config required. Define an
`LLMService`, and the controller reconciles it into a running,
GPU-aware, autoscaled vLLM deployment, and keeps it that way.

## Description

Serving an LLM on Kubernetes normally means hand-maintaining several
coupled objects: a Deployment with the right GPU resource requests and
a readiness probe that actually reflects the model server being ready
(not just the container starting), a Service exposing the right port,
and a KEDA `ScaledObject` wired to the right trigger. Doing this by
hand means every one of those pieces can silently drift out of sync
with the others, or with what a user actually asked for.

This operator collapses that into one object:

```yaml
apiVersion: apps.jerremiah.dev/v1alpha1
kind: LLMService
metadata:
  name: llmservice-sample
spec:
  model: TinyLlama/TinyLlama-1.1B-Chat-v1.0
  image: vllm/vllm-openai:latest
  gpuCount: 1
  cpuRequest: "500m"
  memoryRequest: "4Gi"
  port: 8000
  autoscaling:
    minReplicaCount: 1
    maxReplicaCount: 2
```

The controller continuously reconciles this into a Deployment running
vLLM, a Service exposing it, and a KEDA `ScaledObject` — and keeps
reconciling if anything drifts or gets deleted. This is a controller,
not a one-time provisioning script: deleting the Deployment by
accident, or editing `autoscaling.maxReplicaCount` on the CR, both get
corrected/applied on the next reconcile, not left for a human to
notice.

Validated end-to-end against a real vLLM workload on real GPU
hardware — both locally (minikube, GPU passthrough) and on managed
infrastructure (AWS EKS). See
[`llm-serving`](https://github.com/Jeremiah-Williams1/llm-serving) for
the deployment manifests, cluster configs, and full validation
writeup, including real failure modes hit and fixed along the way.

## `LLMService` spec reference

| Field | Type | Default | Notes |
|---|---|---|---|
| `model` | string | — | Hugging Face model name, passed to vLLM as `--model` |
| `image` | string | `vllm/vllm-openai:latest` | Container image |
| `replicas` | `*int32` | `1` | Fixed replica count when autoscaling isn't set |
| `gpuCount` | `*int32` | `0` | GPUs requested (`nvidia.com/gpu`); also passed as `--tensor-parallel-size` when > 1 |
| `cpuRequest` | string | `100m` | Kubernetes quantity format |
| `memoryRequest` | string | `2Gi` | Kubernetes quantity format |
| `port` | int32 | `8000` | Container/Service port; vLLM's default OpenAI-compatible API port |
| `autoscaling.minReplicaCount` | `*int32` | — | KEDA `ScaledObject` min |
| `autoscaling.maxReplicaCount` | `*int32` | — | KEDA `ScaledObject` max |

## How reconciliation works

- **CRD vs CR vs controller:** the CRD is a schema registered with the
  API server; a `LLMService` object is inert data sitting in etcd; the
  controller (this repo) is the only thing that gives that data
  behavior.
- **Push, not poll:** the reconcile loop fires on watch events. `req`
  passed into `Reconcile` is only a name/namespace — the object is
  always re-fetched fresh, never assumed to be current.
- **Idempotent by design:** `Reconcile` runs repeatedly for the same
  object and must tolerate that — `controllerutil.CreateOrUpdate` is
  used for the Deployment, Service, and `ScaledObject`, so the same
  mutate closure is the single source of truth for both initial
  creation and drift-correction, rather than two hand-rolled paths
  that could go out of sync.
- **Owner references:** every child object (Deployment, Service,
  `ScaledObject`) is owned by its `LLMService`. This does two things —
  deleting the CR cascades and garbage-collects every child
  automatically, and `.Owns(...)` routes child-object watch events
  (e.g. a Deployment's status changing) back to the correct parent's
  `Reconcile` call.
- **Status reflects observed reality, not intent:** `status.phase`
  is set from the Deployment's actual `readyReplicas`, re-fetched
  after `CreateOrUpdate` (the object `CreateOrUpdate` hands back may
  not yet reflect status written by the Deployment controller). This
  is enforced as a genuinely separate concern at the API level via the
  status subresource (`+kubebuilder:subresource:status`) — updating
  spec and updating status are different client calls
  (`r.Update()` vs `r.Status().Update()`).

## Known limitation

KEDA's `ScaledObject` triggers on CPU utilization by default. vLLM's
inference work is GPU-bound — CPU usage barely moves under real
inference load, so the default trigger will not scale this workload
correctly as-is. This is documented, not silently swept under the
rug — see `llm-serving`'s validation notes for the full writeup. The
correct fix is a GPU-utilization (DCGM) or vLLM queue-depth
(`num_requests_waiting`) trigger; not yet implemented here.

## Getting Started

### Prerequisites

- go version v1.26+
- docker version 17.03+ (with `nvidia-container-runtime` set as
  default, for local GPU testing)
- kubectl version v1.11.3+
- Access to a Kubernetes cluster — GPU-scheduling features require a
  cluster with an NVIDIA device plugin installed (not available on
  plain minikube without `--gpus=all`, and not automatic on most
  managed Kubernetes without explicit setup)
- [KEDA](https://keda.sh) installed on the target cluster

### To deploy on a cluster

**Build and push your image:**

```sh
make docker-build docker-push IMG=<some-registry>/llmservice-operator:tag
```

**Install the CRD:**

```sh
make install
```

**Deploy the controller:**

```sh
make deploy IMG=<some-registry>/llmservice-operator:tag
```

> If deploying to a cluster where the image was built locally (e.g.
> minikube), the image also needs to be loaded into the cluster's own
> runtime — `minikube image load <image>` — building into a shared
> Docker daemon via `docker-env` is not sufficient on its own.

**Apply a sample:**

```sh
kubectl apply -k config/samples/
```

### To uninstall

```sh
kubectl delete -k config/samples/
make uninstall
make undeploy
```

## Project Distribution

### Bundled YAML

```sh
make build-installer IMG=<some-registry>/llmservice-operator:tag
```

Generates `dist/install.yaml` — a self-contained bundle of every
resource this project needs, installable with:

```sh
kubectl apply -f https://raw.githubusercontent.com/Jeremiah-Williams1/llmservice-operator/<tag or branch>/dist/install.yaml
```

### Helm Chart

Not currently maintained for this project — the install-time
packaging problem is solved well enough by the bundled YAML above for
now. If revisited, kubebuilder's helm plugin
(`kubebuilder edit --plugins=helm/v2-alpha`) can scaffold one directly
from the existing kustomize manifests.

## Related

- [`llm-serving`](https://github.com/Jeremiah-Williams1/llm-serving)
  — deployment manifests, EKS cluster config, and the real validation
  log (including real failure modes hit and fixed)
- [`llmservice-cli`](https://github.com/Jeremiah-Williams1/llmservice-cli) — Cobra CLI wrapping this operator's API, so
  deploying/checking/rolling back a model doesn't require hand-writing
  CRD YAML

## License

Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.