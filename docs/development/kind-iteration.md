# The kind inner loop

Fast iteration on the controller against a real cluster. Relevant once the
controller is running in-cluster; for host-run development
`make run` against any context is faster still. The goal here is a
seconds-not-minutes edit → deploy → observe loop without recreating the cluster.

## Reuse the cluster

Creating a kind cluster costs tens of seconds; keep one alive across iterations.
`make setup-test-e2e` creates the dedicated e2e cluster only if it doesn't
already exist, so it is safe to re-run. Only delete and recreate when you've
changed the cluster's own shape — Kubernetes version, feature gates, node count.
A stale controller Deployment is cheap to replace; a fresh cluster is not.

> Use the **dedicated** kind cluster, never a dev or prod kubecontext. Confirm
> with `kubectl config current-context` before applying anything.

## Defeat the image cache with unique tags

kind caches images by tag. If you rebuild and reuse `:latest` (or any fixed
tag), the kubelet may run the *old* image because the tag already resolves —
the single most common "my fix didn't take" trap. Give every build a unique
tag:

```
TAG=dev-$(git rev-parse --short HEAD)-$(date +%s)
docker build -t headroom:$TAG .
kind load docker-image headroom:$TAG --name <cluster>
```

A content-addressable tag (commit SHA plus a counter) guarantees the kubelet
pulls what you just built.

## Deploy it the first time

The Deployment comes from the operator Helm chart, which by default asks
cert-manager for the webhook's serving cert, and a fresh kind cluster has no
cert-manager. Install it first, at the version the e2e suite pins
(`certmanagerVersion` in `test/utils/utils.go`). Then install the CRD chart
and deploy the operator pointing at the image you just loaded:

```
kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.20.2/cert-manager.yaml
kubectl wait deployment.apps/cert-manager-webhook --for condition=Available \
  --namespace cert-manager --timeout 5m
make install
make deploy IMG=headroom:$TAG
```

`make test-e2e` installs cert-manager only when none is present, and then
uninstalls it when it finishes. Install it yourself first, as above, and the
suite leaves it in place on a reused cluster.

`make deploy` runs `helm upgrade --install` with `image.repository` and
`image.tag` split out of `IMG`. The chart's `imagePullPolicy` is
`IfNotPresent`, so the kubelet uses the image `kind load` put on the node
rather than trying to pull `headroom:$TAG` from a registry. Both targets act on
the current kubecontext, so check it first.

## Roll the new image without redeploying

Once the Deployment exists, don't re-run Helm for a code change — just point it
at the new tag:

```
kubectl set image deployment/kube-headroom-controller-manager manager=headroom:$TAG -n kube-headroom-system
kubectl rollout status deployment/kube-headroom-controller-manager -n kube-headroom-system
```

`kubectl set image` triggers a rollout in place; `rollout status` blocks until
the new pod is serving. This is the hot path of the loop. Helm doesn't know
about the change, so the next `make deploy` resets the image to whatever `IMG`
it's given.

## Debug with targeted pods

To observe policy behavior, schedule small, disposable workloads with explicit
requests rather than reasoning in the abstract:

```
kubectl run slack-probe --image=registry.k8s.io/pause:3.9 \
  --overrides='{"spec":{"containers":[{"name":"p","image":"registry.k8s.io/pause:3.9","resources":{"requests":{"cpu":"500m"}}}]}}' \
  -n <managed-namespace>
```

Then watch the controller act:

```
kubectl get pod slack-probe -n <ns> -o jsonpath='{.spec.containers[0].resources.limits.cpu}{"\n"}'
kubectl describe pod slack-probe -n <ns>          # events + status annotation
kubectl logs deploy/kube-headroom-controller-manager -n kube-headroom-system -f
```

Scale a probe up or down to change node slack and confirm limits move the way
the policy predicts. Delete probes when done — they exist to move slack, not to
stay running.

## The loop, condensed

1. Edit Go.
2. `make test` (catch it before the cluster — see [testing.md](testing.md)).
3. Build with a unique tag, `kind load`.
4. First time: cert-manager, then `make install` +
   `make deploy IMG=headroom:$TAG`. After that:
   `kubectl set image` + `rollout status`.
5. Poke with a probe pod; read limits, events, logs.
6. Repeat. Recreate the cluster only when its shape changes.
