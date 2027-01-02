# Argo CD Deployment Bundle

Bundler Version: v0.0.0-golden
Recipe Version: v1.0.0

## Overview

This bundle contains Argo CD Application manifests for deploying AI Cluster Runtime (AICR) components using the App of Apps pattern.

## Components

The following components are included in deployment order:

| Component | Type | Version | Sync Wave | Namespace |
|-----------|------|---------|-----------|-----------|
| gpu-operator-pre | Local chart | - | 0 | privileged-gpu-operator |
| gpu-operator | Helm | 25.3.3 | 1 | privileged-gpu-operator |
| gpu-operator-post | Local chart | - | 2 | privileged-gpu-operator |

## Prerequisites

- Kubernetes cluster with Argo CD installed
- AICR's health check for `Application` objects in the `argocd-cm` ConfigMap.
  Without it, Argo CD does not wait for one sync wave to become healthy
  before it starts the next. See
  [Sync Waves and Child Health](https://github.com/NVIDIA/aicr/blob/main/docs/user/cli-reference.md#sync-waves-and-child-health).
- Argo CD CLI (`argocd`) configured
- Git repository for storing these manifests
- kubectl configured with cluster access

## Deployment Steps

### 1. Prepare Git Repository

Push this bundle to your GitOps repository:

```bash
cd <bundle-directory>
git init
git add .
git commit -m "Add AICR manifests"
git remote add origin YOUR_REPO_URL
git push -u origin main
```

### 2. Update Repository URL

`repoURL` is baked into both `app-of-apps.yaml` *and* every per-component
`NNN-<component>/application.yaml` (path-based child Applications inherit
the bundle's repo URL — Argo CD does not propagate the parent's `repoURL`
to children). Update all of them in one pass:

```bash
# Update repoURL across the parent and every per-component application.yaml
find . -name 'application.yaml' -o -name 'app-of-apps.yaml' \
  | xargs sed -i 's|https://github.com/YOUR-ORG/YOUR-REPO.git|YOUR_ACTUAL_REPO_URL|g'
```

To avoid the rewrite, regenerate the bundle with `--repo` so the URL is
populated at bundle time:

```bash
aicr bundle --deployer argocd --repo YOUR_ACTUAL_REPO_URL ...
```

### 3. Apply App of Apps

```bash
kubectl apply -f app-of-apps.yaml
```

### 4. Monitor Deployment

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
just `values.yaml` + `application.yaml` — the Application is multi-source
(upstream Helm repo + your git repo for values). KindLocalHelm folders
(`Chart.yaml` + `templates/`) carry the wrapped chart bytes plus a
path-based single-source `application.yaml`.

```text
<bundle-directory>/
├── app-of-apps.yaml           # Parent application
├── README.md                  # This file
├── 001-gpu-operator-pre/
│   ├── Chart.yaml             # Wrapped local chart
│   ├── templates/             # Rendered manifests
│   ├── values.yaml            # Static values
│   └── application.yaml       # Path-based Application (sync-wave: 0)
├── 002-gpu-operator/
│   ├── values.yaml            # Static values (multi-source helm.valueFiles)
│   └── application.yaml       # Multi-source Application (sync-wave: 1)
├── 003-gpu-operator-post/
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
- **Wave 0**: gpu-operator-pre
- **Wave 1**: gpu-operator
- **Wave 2**: gpu-operator-post

## Customization

### Modifying Values

Edit the `values.yaml` file in each Helm component directory to customize the deployment.

### Changing Deployment Order

Modify the `sync-wave` annotation in each `application.yaml` to change deployment order.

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
