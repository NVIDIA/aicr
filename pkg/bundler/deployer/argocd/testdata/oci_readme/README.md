# Argo CD Deployment Bundle

Bundler Version: v0.0.0-golden
Recipe Version: v1.0.0

## Overview

This bundle contains Argo CD Application manifests for deploying AI Cluster Runtime (AICR) components using the App of Apps pattern.

## Components

The following components are included in deployment order:

| Component | Type | Version | Sync Wave | Namespace |
|-----------|------|---------|-----------|-----------|
| gpu-operator | Helm | 25.3.3 | 1 | gpu-operator |
| gpu-operator-post | Local chart | - | 2 | gpu-operator |

## Prerequisites

- Kubernetes cluster with Argo CD v3.1 or later installed
- AICR's health check for `Application` objects in the `argocd-cm` ConfigMap.
  Without it, Argo CD does not wait for one sync wave to become healthy
  before it starts the next. See
  [Sync Waves and Child Health](https://github.com/NVIDIA/aicr/blob/main/docs/user/cli-reference.md#sync-waves-and-child-health).
- Argo CD CLI (`argocd`) configured
- OCI registry that Argo CD can read, for storing this bundle
- kubectl configured with cluster access

## Deployment Steps

### 1. Publish the Bundle

Argo CD pulls this bundle from `oci://registry.example.com/aicr/bundle` at tag
`v1.0.0`. If you built it with `--output oci://...` for that
repository, `aicr bundle` has already pushed it there. Otherwise, publish it
before the next step, in one of these ways:

- Build it again with `--output oci://registry.example.com/aicr/bundle:v1.0.0`,
  which pushes it.
- Build it with `--repo oci://registry.example.com/aicr/bundle` and
  `--output oci-layout:<directory>:v1.0.0`, which writes it to a
  new directory, and copy it to the repository. See
  [OCI Layout Output](https://github.com/NVIDIA/aicr/blob/main/docs/user/cli-reference.md#oci-layout-output).

### 2. Apply App of Apps

```bash
kubectl apply -f app-of-apps.yaml
```

### 3. Monitor Deployment

```bash
# Watch application sync status
argocd app list

# Refresh the parent application, so the next command does not read an old status
argocd app get nvidia-stack --refresh

# Watch sync progress
argocd app wait nvidia-stack
```

Argo CD stops retrying a sync that keeps failing, and `argocd app wait` then
waits without end. Once the cause is fixed, start the sync again with
`argocd app sync nvidia-stack`.

## Directory Structure

Each `NNN-<component>/` folder is one of two kinds, distinguished by the
presence of `Chart.yaml`. KindUpstreamHelm folders (no `Chart.yaml`) carry
just `values.yaml` and `application.yaml`. The Application has the upstream
chart as its one source, with the values inlined under
`spec.source.helm.values`. KindLocalHelm folders
(`Chart.yaml` + `templates/`) carry the wrapped chart bytes plus a
path-based single-source `application.yaml`.

```text
<bundle-directory>/
├── app-of-apps.yaml           # Parent application
├── README.md                  # This file
├── 001-gpu-operator/
│   ├── values.yaml            # Record of the values, not read by Argo CD
│   └── application.yaml       # Application with inlined values (sync-wave: 1)
├── 002-gpu-operator-post/
│   ├── Chart.yaml             # Wrapped local chart
│   ├── templates/             # Rendered manifests
│   ├── values.yaml            # Static values
│   └── application.yaml       # Path-based Application (sync-wave: 2)
```

`--dynamic` is not supported with `--deployer argocd` — use `--deployer
argocd-helm` for install-time values. The helm-deployer files
(`install.sh`, `upstream.env`, `cluster-values.yaml`) are intentionally
omitted; Argo's repo-server never consumes them.

## Sync Waves

A wave waits for the one before it only with the health check listed under
Prerequisites. Components are deployed in order using Argo CD sync-waves:
- **Wave 1**: gpu-operator
- **Wave 2**: gpu-operator-post

## Customization

### Modifying Values

Rebuild the bundle with the flags it was built with, and add
`--set <component>:<path>=<value>` for each change, or `--set-json` for a list or
an object. Give a new tag in `--output`, as step 1 shows, because the tag is
written into the bundle when it is built. Then apply the new `app-of-apps.yaml`.

Do not edit `values.yaml` in a folder without a `Chart.yaml`. Argo CD does not
read that file, so the edit changes nothing on the cluster. Argo CD reads the
values inlined under `spec.source.helm.values` in the folder's
`application.yaml`.

### Changing Deployment Order

The sync waves follow `dependencyRefs` in the recipe, or `deploymentOrder` in a
bundle built with `--serial`. Change the recipe, then rebuild and publish the
bundle as under Modifying Values. A rebuild replaces any edit to the `sync-wave`
annotation in an `application.yaml`.

## Troubleshooting

### Application Not Syncing

```bash
# Check application status
argocd app get <app-name>

# Force sync
argocd app sync <app-name> --force

# View application logs
argocd app logs <app-name>
```

### Resource Conflicts

If resources already exist, you may need to adopt them:

```bash
argocd app sync <app-name> --replace
```

## References

- [Argo CD Documentation](https://argo-cd.readthedocs.io/)
- [App of Apps Pattern](https://argo-cd.readthedocs.io/en/stable/operator-manual/cluster-bootstrapping/)
- [Sync Waves](https://argo-cd.readthedocs.io/en/stable/user-guide/sync-waves/)
