# Headroom v0.3.0 — v1beta1 API and a leaner manager

*2026-12*

[v0.3.0](https://github.com/karlkfi/kube-headroom/releases/tag/v0.3.0) moves
`HeadroomConfig` to v1beta1, cuts the manager's memory per pod, and picks up the
Go and otel vulnerability fixes. Everyone on v0.2.0 should upgrade. The
[release notes](https://github.com/karlkfi/kube-headroom/releases/tag/v0.3.0)
have the full list, the upgrade steps and what was tested.

## What changes for you

- **`HeadroomConfig` is v1beta1.** It is now the stored version. v1alpha1 is
  still served with the same schema, but every request through it returns a
  deprecation warning. Your existing `cluster` object needs no change; move your
  manifests to `apiVersion: kube-headroom.dev/v1beta1` before a later release
  stops serving v1alpha1.
- **The manager uses far less memory.** Its pod cache drops fields Headroom never
  reads. Run as a local process against 3,009 pods on kind, it went from 214 MB
  resident to 105 MB.
  The [runbook](../runbook.md) has the new sizing rule.
- **`clientQPS` is now a real total.** v0.2.0 gave each API client its own budget,
  so in a test harness a bulk change at the default 50 QPS averaged 188 requests
  a second. Bulk changes are slower at the same setting: in that harness, turning
  `dryRun` off over 480 pods took about 27s instead of about 8s.
- **Optional alert rules.** Set `prometheusRule.enable: true` to install the
  runbook's four alerts as a `PrometheusRule`.
- **VPA skips are visible.** `headroom_node_vpa_skipped_pods` counts pods left
  alone because a VPA can write their CPU limit, and `headroom_vpa_api_state`
  shows whether listing VPAs works.
- **Headroom cleans up after itself.** A pod it stops managing loses its
  `kube-headroom.dev/status` annotation. The CPU limit stays.

## One-way step

Once the v0.3.0 CRD chart is installed, the CRD chart cannot be rolled back to
v0.2.0, because the API server will not drop a version it has stored objects in.
Rolling back the operator chart still works. Upgrade the CRD chart first.

## Upgrade

```sh
helm upgrade --install kube-headroom-crds \
  oci://ghcr.io/karlkfi/charts/kube-headroom-crds --version 0.3.0

helm upgrade --install kube-headroom \
  oci://ghcr.io/karlkfi/charts/kube-headroom --version 0.3.0 \
  --namespace kube-headroom-system --create-namespace
```

If you copied the runbook's VPA or deferred-resize alerts, replace them: the old
expressions fired as soon as a series appeared.
