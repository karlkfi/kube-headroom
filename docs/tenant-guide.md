# Headroom tenant guide

For application teams whose namespaces are managed by Headroom. If you operate
the controller, see the [runbook](runbook.md); to decide whether your workload
should be managed at all, see the [applicability matrix](applicability.md).

## The contract

> **Your CPU request is guaranteed.** Your CPU *limit* is your request plus a
> fair share of whatever CPU the node hasn't promised to anyone else — high on
> a quiet node, back to your request on a full one. If you need more sustained
> CPU, request more. Your limit shrinking is not an incident — it means the
> node got busier, and you still have everything you requested.

That is the whole model. On an empty node your ceiling approaches the node's
capacity, so nothing throttles pointlessly. As the node fills with other pods'
*requests*, your ceiling shrinks toward your request — which is exactly the share
the kernel's `cpu.weight` fair-sharing would give you under contention anyway, so
behavior is coherent at both extremes.

Headroom only ever changes `limits.cpu`. It never touches your requests, your
memory, or anything else, and it never changes where your pods are scheduled.

## What you'll see

- Your pod's `spec...resources.limits.cpu` moves over time — `kubectl get pod`
  shows the actually-enforced ceiling (the spec is the source of truth; there is
  no hidden node-agent state).
- A status annotation explaining the current ceiling:

  ```sh
  kubectl get pod <pod> \
    -o jsonpath='{.metadata.annotations.kube-headroom\.dev/status}' | jq
  # {"factor":"2.00","slack":"8000m","managedRequests":"8000m","nodePods":14,...}
  ```

- A `CPULimitAdjusted` event on each change, e.g.
  `1500m → 3000m (node factor 2.00, slack 8/16 cores)`.

**A shrinking limit is normal.** It is the node getting busier, not an outage.

## Opting in and out

Enrollment is per **namespace** and is normally done by your platform team:

```sh
kubectl label ns <your-namespace> kube-headroom.dev/mode=managed
```

To exclude a single pod inside a managed namespace, set the label on the pod
template (fail-closed enum keyword — `unmanaged`, not a boolean):

```yaml
metadata:
  labels:
    kube-headroom.dev/mode: unmanaged
```

Pods that are Guaranteed QoS, BestEffort, set pod-level `spec.resources`, sit under a
[VPA that writes CPU limits](#vpa), or have no CPU request are never managed regardless
of labels (see [applicability](applicability.md)).
A pod with pod-level `spec.resources` gets no birth limit from Headroom either, so
without a pod-level CPU limit, any container with no CPU limit has no ceiling at all.
That includes an empty `resources: {}`: on Kubernetes 1.35 and 1.36.1 it makes the pod
BestEffort, so Headroom never manages it. Delete the block if you want Headroom to.

## Every container that does work needs a CPU request

Headroom caps **containers**, and only the ones that request CPU. A managed pod
can hold a container with no CPU request; that container gets no limit and runs
unbounded, while the rest of the pod is managed normally. Nothing warns you.

The usual way to hit this is a sidecar that runs the real work. A CI pod with a
job container that requests 16 CPUs and a Docker-in-Docker sidecar that requests
nothing gets a ceiling on the job container — but the build runs inside
containers the sidecar starts, under the sidecar's cgroup, so the build is
uncapped. The same goes for any sidecar that runs a build daemon, a proxy doing
heavy work, or a data loader.

Give every app and sidecar container that does real work a CPU request sized for
that work. Your platform team may enforce this with an admission policy, in which
case a pod missing a request is rejected and the error names the container; for
a Deployment or Job, look for a `FailedCreate` event on its ReplicaSet or Job. The
same policy rejects a pod with pod-level `spec.resources` and no CPU ceiling: set
`spec.resources.limits.cpu`, or a CPU limit on the containers the error names.

## "I'm being throttled / I need more CPU"

If you are throttled, the node is booked and your ceiling has collapsed toward
your request. The fix is **self-service: raise your CPU request.** Raising your
request buys three things at once — more guaranteed schedulable capacity, a
larger CFS weight under contention, *and* a larger share of node slack (a higher
dynamic ceiling). There is no way to get sustained large CPU by requesting little.

Deciding *what* to raise the request to is a usage-histogram question that
belongs to **VPA's recommender**, not Headroom. Run VPA in recommendation mode
(`updateMode: "Off"`) and read `status.recommendation`, or let it auto-apply with
the recipe below.

## Cap your own ceiling

Some workloads genuinely shouldn't exceed a set parallelism (e.g. a
`GOMAXPROCS`-pinned service). Cap the ceiling per pod with an annotation:

```yaml
metadata:
  annotations:
    kube-headroom.dev/max-cpu: "4"   # never raise this pod's limit above 4 cores
```

Headroom will never set the limit above `min(nodeAllocatable, your max-cpu)`,
with one exception: a floor outranks the cap. The limit never drops below your
CPU request. If every container's memory request equals its memory limit, it
stays one quantum (10m by default) above that request, because Kubernetes
refuses a resize that would make the pod Guaranteed. So a memory-pinned pod with
a 100m request and `max-cpu: 100m` runs at 110m.

A LimitRange in your namespace caps the limit the same way, whatever `max-cpu`
says. A pod's limit is split across its containers by request, so a per-container
`max` stops the pod when the container with the largest request reaches it. A per-container `max` with no `default` also gives every container in the namespace that
`max` as its default limit and request, so a container with no CPU request books it;
the [runbook](runbook.md#limitrange-default) lists the effects.

## Runtimes that read CPU quota once at startup

**This is the most common surprise.** Some runtimes size their thread pools from
the CPU limit *at container start* and never re-read it:

- **JVM ergonomics** (`-XX:ActiveProcessorCount` derived from the cgroup quota).
- **Go** binaries that pin `GOMAXPROCS` from the limit at boot (e.g. via
  `automaxprocs`).

Headroom raises the cgroup ceiling live, but a boot-time-sized thread pool won't
grow to use it — so the extra headroom is available to the kernel but not to your
runtime's parallelism. Options:

- Set `GOMAXPROCS` / thread counts **explicitly** to your intended steady-state
  parallelism rather than deriving them from the (now-dynamic) limit.
- Use a runtime knob that **re-reads** the quota periodically, if available.
- Accept birth-limit sizing: the admission webhook (when enabled) seeds a
  generous limit at CREATE time, which is a good value for boot-time-sized
  runtimes even though later live raises won't be picked up.

Either way, note that a raised *limit* does not change `GOMAXPROCS` for you —
runtime tuning is yours to own.

This class of problem is much bigger than the JVM and Go — Python, Node.js,
.NET, Rust, OpenMP/BLAS, and most ML/GPU frameworks all size parallelism from
some CPU count at startup. See the [CPU footguns catalog](cpu-footguns.md) for
the per-runtime symptoms and workarounds.

## Using Headroom together with VPA

<a id="vpa"></a>
Headroom (owns `limits.cpu`) and VPA (owns **requests**) compose cleanly —
**verified in the Phase 0 spike** (Q2d): the two controllers patch disjoint
resource leaves via the resize subresource with distinct field managers, ownership
is granular per leaf, and steady state is conflict-free (no field flapping, zero
restarts). The one requirement is that VPA must manage **requests only**:

```yaml
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata:
  name: my-app
spec:
  targetRef:
    apiVersion: apps/v1
    kind: Deployment
    name: my-app
  updatePolicy:
    updateMode: "InPlaceOrRecreate"     # in-place, no restart when possible
  resourcePolicy:
    containerPolicies:
      - containerName: "*"
        controlledValues: RequestsOnly  # <-- REQUIRED: VPA sets requests, not limits
```

- `controlledValues: RequestsOnly` — VPA moves `requests.cpu`; Headroom owns
  `limits.cpu`. VPA's request changes are just inputs to Headroom (a
  request-change event re-triggers the node recompute).
- The **first** write by each controller performs a one-time ownership transfer
  of its leaf (from `kube-controller-manager`); this is expected and does not
  cause churn afterward.

> **A VPA that can write CPU limits keeps Headroom off your pod.** That includes the
> default `controlledValues: RequestsAndLimits`, which scales limits in proportion to
> requests, in any `updateMode` except `Off`. Headroom leaves those pods unmanaged and
> emits one `VPAManagesLimit` warning event per pod. Switch the VPA to `RequestsOnly`
> to use both, and Headroom picks the pod up within about 30 seconds.

A skipped pod still counts toward its node's slack, and gets no birth limit. If
Headroom already set a limit, the pod keeps it until VPA scales it or the pod is
recreated, but Headroom removes its `kube-headroom.dev/status` annotation. It does
the same for any pod it stops managing, an opted-out one included. A
pod with no CPU limit at all stays uncapped.

VPAs in recommendation mode (`updateMode: "Off"`) write nothing and never affect
management, and neither does a VPA whose policy leaves CPU out with
`controlledResources: ["memory"]` or sets `mode: "Off"` for the containers.

Headroom finds a VPA through the pod's controller: a Deployment, StatefulSet,
DaemonSet, ReplicaSet, Job, CronJob, or any custom controller that owns its pods
directly. If your VPA targets a custom resource that owns a Deployment, Headroom does
not see it and the two will overwrite each other, so opt those pods out with
`kube-headroom.dev/mode: unmanaged`.

The match goes by name, so it can skip a pod VPA would leave alone. A VPA on
StatefulSet `dup` also skips the pods of Deployment `dup`, and a VPA naming a
Deployment's ReplicaSet skips that Deployment's pods. The `VPAManagesLimit` event
names the VPA, so rename the workload or remove the VPA to get the pod back.

## A note on HPA

CPU-utilization HPA computes against **requests**, so it is structurally
unaffected. One behavioral change to expect: throttling used to silently cap the
HPA signal (a pod pinned at its limit reports bounded usage). With Headroom,
unthrottled pods reveal true demand, so utilization can exceed 100% of request
and HPA may scale out earlier. This is correct — demand is no longer masked — but
if you tuned your HPA thresholds around the old capped signal, review your
stabilization windows when you adopt Headroom.
