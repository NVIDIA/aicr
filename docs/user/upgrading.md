# Upgrading a Deployed Stack

Moving a cluster from one AICR release to a newer one. The short version: regenerate, **check**, then apply.

```shell
aicr recipe --service eks --accelerator h100 --intent training -o new-recipe.yaml
aicr upgrade-check --from ./old-bundle --to new-recipe.yaml --deployer helm
aicr bundle -r new-recipe.yaml --deployer helm -o ./bundles
```

The middle step is the one this page is about. The first step takes one more flag this page also covers, `--inherit-from`, for when a component's namespace, chart, source, path, manifest files or pre-manifest files moved between the two AICR releases. See [When a component moves namespace](#when-a-component-moves-namespace).

## Why a check step exists

A new AICR release moves chart version pins. Most of those moves are ordinary and a deployer absorbs them. Some are not: a CRD is renamed, a default flips, an API group changes, and the upgrade damages a running cluster in a way no deployer reports as a failure.

Nothing in `aicr recipe` or `aicr bundle` can tell you which kind you are looking at. `bundle` has a recipe and no source version, so it cannot compute a transition at all. A pin says what a **new** deployment gets; it says nothing about moving an **existing** one. The most `bundle` can do is carry the guidance for boundaries whose `to` range contains its own pins, conditioned on where you might be starting from; see [Upgrade guidance in the bundle](bundling.md#upgrade-guidance-in-the-bundle). That guidance is not a verdict for your move.

`aicr upgrade-check` compares two artifacts and answers that question per component, from [transition records](../contributor/upgrade-records.md) written by whoever bumped the pin.

## Running it

Keep the bundle you deployed, or at least the recipe you deployed from. `--from` always needs one of them: it is the only record of where your cluster came from, and without it there is nothing to compare. Prefer the bundle. Both compare versions and namespaces, but only a bundle records the values it installed with, which is what the [object-name comparison](#when-a-components-objects-are-renamed) reads; given a recipe, that comparison is skipped and the report says so.

If you have already generated the recipe you intend to move to, name both:

```shell
aicr upgrade-check --from ./old-bundle --to new-recipe.yaml --deployer helm
```

If you have not, omit `--to` and ask the other useful question:

```shell
aicr upgrade-check --from ./old-bundle --deployer helm
```

That re-resolves your artifact's own criteria against the running binary's pins, answering "am I behind, and does catching up hurt?" rather than "is this specific move safe?". It is usually the question you actually have.

`--deployer` is required whenever a component carries steps, because steps differ per deployer and the tool will not guess. Pass the same value you pass to `aicr bundle`.

## What is actually running here?

Both forms above compare artifacts, so they answer for the recipe you *think* you deployed. If somebody applied a chart by hand, or a prior upgrade only half landed, the artifact in git no longer says where the cluster is. Ask the cluster instead:

```shell
aicr upgrade-check --from cluster --to new-recipe.yaml --deployer helm
```

That reads the record your deployer leaves behind, and only that one: Helm's release records for `helm`, `helmfile`, `terraform`, `flux` and `fleet`, and Argo CD's `Application` objects for `argocd` and `argocd-helm`, which write no per-component Helm release at all. The `--to` side is still an artifact; there is nothing in a cluster to upgrade *to*.

With `--deployer fleet`, read the downstream cluster the bundle installed into, not the Rancher management cluster you applied the `GitRepo` or `HelmOp`s to: the Fleet agent writes the Helm release records where it installs. The exception is a bundle generated with `--fleet-namespace fleet-local`, which installs into the management cluster itself.

Two flags stop being optional here. `--to`, because a cluster carries no criteria to re-resolve, so the "am I behind?" form has nothing to work from. And `--deployer`, whether or not any component turns out to carry steps: a release name encodes the deployer that wrote it (flux composes `<targetNamespace>-<name>`, Argo CD prepends a prefix you set), so without one nothing installed maps to a component and the read could only report an empty cluster.

**Permissions it needs.** The read lists across all namespaces, so the identity in your kubeconfig needs cluster-scoped `list` on what your deployer writes. For `helm`, `helmfile`, `terraform`, `flux` and `fleet`, that is `secrets` and `configmaps`: Helm stores each release record in one or the other, and the read reads both. It selects only Helm release records (label `owner=helm`), but `list secrets` at cluster scope lets that identity read every Secret in the cluster, so grant it knowingly. For `argocd` and `argocd-helm`, that is `applications.argoproj.io`, plus `secrets` when an `Application` names its destination cluster instead of giving its server address, because the name is resolved through Argo CD's cluster Secrets, and `configmaps` in the operator's namespace when the [AICR Operator](../operator/index.md) wrote an `Application`, because its version is read from the operator's plans there. That namespace is `aicr-system` unless you pass `--operator-namespace`. A denied list on any of these fails the run and names the permission to grant. The [at-risk scan](#objects-the-upgrade-could-destroy), which `--from cluster` turns on, also lists each resource kind it scans cluster-wide; where that is denied, its section reports the scan as failed and the comparison still runs. The [CRD owner check](#crds-another-release-owns) lists `customresourcedefinitions` on the same terms.

**What the read is, and what it is not.** It answers *which version is installed*, authoritatively, including where that has drifted from git. It answers nothing else. Only an established version counts: a Helm release whose newest revision reached `deployed`, and an Argo CD `Application` revision that a sync completed, never the pin it is configured to reach. A pending or failed Helm upgrade reads as `unversioned`, because the old version may still be running; an Argo CD `Application` still syncing reads at its last completed sync, or as `unversioned` if it has none. An `Application` the AICR Operator wrote pins its chart by digest, so its version is the one the operator's plan records for the digest that sync deployed; when no plan records it, the run fails and says what to use instead: `--from <bundle>` with the operator's bundle (`kubectl aicr reproduce` prints how to pull it) or `kubectl aicr describe`, or, when no resolved plan in the operator's namespace records the digest and that namespace holds no plans, only plans the operator rebuilt from its `Application`s, or only such a plan records the digest, a bundle you kept. A component the read places but cannot version, such as one whose release record cannot be read, also reads as `unversioned` rather than disappearing, so it fails the run instead of reading as newly installed. Both are records of what was applied, not observations. A resource somebody edited by hand leaves both untouched, and reading them will not tell you it happened. Treat the answer as "what was installed here", not "what this cluster looks like".

The report grows a `READ FROM CLUSTER` block above the rows, naming the kubeconfig it read and accounting for each reader. On an Argo CD management cluster, `Application`s deploying to other clusters are left out and counted as `remote`. Only what deploys into the cluster you read counts as installed. A prefixed `Application` deploying outside every namespace its component is expected in is counted as `unplaced`, unless it cannot be decoded, in which case it stays `unreadable`. When no other record for the component established a version, the component's row reads `unversioned` and names that `Application`. Its `context` line reads `-` because the current context is not yet reported, so check it yourself with `kubectl config current-context`. Read it before you read the verdicts. A run that recognized nothing is reported rather than failed, and says so explicitly, because every row then reads "added" and three causes look identical from the rows alone: a genuinely bare cluster, the wrong cluster, or components installed by a deployer other than the one you named.

A component installed outside its registry default namespace is still found: the read also tries the namespace your `--to` recipe puts it in (an overlay or mixin can move it, and `--inherit-from` keeps it where it was), and under `flux` the namespace the release itself records. A strict run also fails when the block reports AICR-stamped releases that match no component, since that means the read lost track of something AICR installed.

One axis the cluster read does not cover is the namespace. [When a component moves namespace](#when-a-component-moves-namespace) is an artifact-to-artifact comparison only: the read recovers a version and no namespace, because the namespace is an input to the attribution rather than something the records hand back, and three of the seven deployers could not report one at all. A relocation row therefore never appears against `--from cluster`. Keep the artifact comparison for that question.

## Objects the upgrade could destroy

A different question about the same cluster: not what is installed, but what is sitting there that an upgrade might take with it. `--scan-cluster` answers it.

```shell
aicr upgrade-check --from old-recipe.yaml --to new-recipe.yaml \
  --deployer helm --scan-cluster
```

The scan is its own axis rather than a mode. It needs a cluster wherever the `--from` side came from, so scanning a live cluster while comparing two artifacts, as above, is a normal thing to do. `--from cluster` turns it on for you, and `--scan-cluster=false` turns it back off if you do not want it there.

For the resource kinds the *crossed* transition records name, it lists each kind cluster-wide and reports every object carrying neither Helm's ownership markers (`app.kubernetes.io/managed-by=Helm` together with a `meta.helm.sh/release-name` annotation, or with a `helm.sh/hook` annotation naming a `pre-upgrade` or `post-upgrade` phase, since Helm never gives a hook a release name and an upgrade re-creates only those hooks) nor Argo CD's `argocd.argoproj.io/tracking-id`. It requests only each object's metadata. What it is trying to stop is your own custom resources going away with a CRD that a component removes. AICR did not create them and cannot put them back.

Because the test is positive, an object carrying no marker AICR recognizes is reported. Something a fourth tool owns will show up here. That is the intended direction of error: a spurious line of output costs you a moment, a missing one costs the object.

Two cases follow from that test. Any Helm release or Argo CD `Application` counts as an owner, not only AICR's, so your own custom resources managed by your own chart or `Application` are treated as owned and not reported: your deployer can usually re-apply them, but only once the kind exists again. And Argo CD 2.x tracks resources by the `app.kubernetes.io/instance` label by default rather than the annotation, so on such a cluster every Argo-managed object of a scanned kind is reported, including ones your own deployer manages. The scan stays conservative there on purpose, since treating that generic label as ownership would hide real findings.

**Findings never fail the run.** Blocking an upgrade over resources AICR does not own is a claim it has not earned, so the section is advisory and the exit code ignores it entirely. Acting on it is yours: confirm each object is expected to survive this upgrade, or back it up, before you apply.

**An empty section is not an all-clear.** The `AT RISK` section prints on every run, including runs that touched no cluster, and states which case it is: no cluster access was requested, the scan was explicitly turned off, no crossed record names a resource kind, or the scan read objects and found every one of them owned. Check which one you are looking at before reading it as a clean bill of health.

## CRDs another release owns

The same scan answers one more question: does any CRD the target installs already belong to a different Helm release? That is usually because a CRD moved from one component to another between two AICR releases, but the owner can also be another product's release, or no release at all.

The `CRD OWNERS` section reports it before you apply. For each CRD it finds in the target's manifest files, it reads the live CRD and lists the ones whose `app.kubernetes.io/managed-by` label and `meta.helm.sh/release-name` and `meta.helm.sh/release-namespace` annotations do not name the release the target installs them from:

```text
CRD OWNERS (advisory)
  CustomResourceDefinitions the target installs from manifest files, compared
  with the Helm release each one names as its owner on the cluster. A CRD that
  names another release, or none, has to change hands before the target owns
  it. Advisory only: this never changes the exit code.

  10 CRDs in the target's manifest files, 10 installed on the cluster.

  COMPONENT         CRD                                 OWNED BY                                    INSTALLED FROM
  ---------         ---                                 --------                                    --------------
  gateway-api-crds  gateways.gateway.networking.k8s.io  agentgateway-system/agentgateway-crds-post  gateway-api-system/gateway-api-crds

  1 CRD owned by something else. Before applying:
  ...
```

A listed CRD is exposed to two separate failures.

**The new release fails to install.** Helm refuses to install a release over an object another release owns, and stops on `invalid ownership metadata`. Whether you hit that depends on the deployer:

| Deployer | What happens to a listed CRD |
|---|---|
| `helm`, `helmfile`, `terraform` | The install fails until the CRD names the new release. |
| `fleet` | The first install of a release fails the same way, and the bundle stays not ready. A release Fleet has already installed takes the CRD over from another Fleet release on its next upgrade, but not from a release the `helm` CLI installed: that upgrade fails on a conflict. |
| `flux` | helm-controller takes the CRD over when it installs or upgrades the release, unless `disableTakeOwnership` is set on the HelmRelease. Nothing fails. |
| `argocd`, `argocd-helm` | Not checked. Argo CD applies manifests without Helm's ownership check. |

**The old release deletes the CRD**, and every object of its kind with it. There are two ways that happens:

| What happens to the release under `OWNED BY` | Helm deletes the CRD unless |
|---|---|
| It is upgraded to a version without the CRD | the live CRD carries `helm.sh/resource-policy: keep`. Who owns the CRD by then makes no difference. |
| It is uninstalled | the manifest the release was installed from marks the CRD `helm.sh/resource-policy: keep`. Adding the annotation to the live CRD afterwards does not count. Helm 4.3 and later also leave a CRD alone once it names another release, and so do Flux and Fleet versions that embed it: helm-controller 1.7 and later, and Fleet 0.17 and later. Earlier helm-controller and Fleet versions, Helm 3, Helm 4.0 through 4.2 and Terraform's Helm provider delete it anyway. |

Most CRDs AICR ships carry the keep policy in their manifests, but not all of them do, and one installed by an older bundle, or from your own `manifestFiles`, may not. Check every listed CRD as shown below instead of assuming it is kept.

### Hand the CRDs over

Check `OWNED BY` first. A CRD moving between AICR components is owned by a release of the AICR bundle you applied before. One owned by another product's release, or by no release at all, is a different situation, and the loop below must not touch it: handing it over removes Helm's refusal, after which each release overwrites the CRD's ownership on its next upgrade and whichever owns it last decides when it is deleted. Resolve that owner first.

Then do both steps, under every deployer, for each CRD an earlier AICR release owns, before you apply the target or remove anything. The keep policy protects the CRD when the old release is upgraded. The ownership change lets the new release install. Set `OLD_RELEASES` to the `OWNED BY` entries you confirmed are AICR's, written as that column shows them, `<namespace>/<release>`, so a release of the same name in another namespace does not count. This loop reads one kubeconfig file for both `aicr` and `kubectl`: `KCFG` defaults to `KUBECONFIG`, as the `upgrade-check` whose `OWNED BY` entries you read resolved it, then to `~/.kube/config`, and the loop refuses a value that lists several files. It saves the JSON report, stops if `upgrade-check` fails or with the reason if the section was not checked, and names every CRD it skips. A CRD that already names the release the target installs it from is not skipped: the same write adds the keep policy it may lack. For each finding it reads the owner from the cluster, not from the report, counting only a CRD labelled `app.kubernetes.io/managed-by=Helm` as owned, as the report does, and makes both changes in one write that carries the CRD's `resourceVersion`, so the API server refuses the write if anything changed the CRD after it was read. It needs `jq`:

```bash
DEPLOYER="helm"   # the deployer you deploy with: the report's release names depend on it
KCFG="${KUBECONFIG:-${HOME}/.kube/config}"   # one file: aicr and kubectl must read the same cluster
OLD_RELEASES="agentgateway-system/agentgateway-crds-post"   # space-separated
if [[ "${KCFG}" == *:* ]]; then
  echo "KCFG lists several files; edit the KCFG line above to name the one kubeconfig file of the cluster OWNED BY was read from" >&2
elif ! aicr upgrade-check --from cluster --to new-recipe.yaml --deployer "${DEPLOYER}" \
    --kubeconfig "${KCFG}" --format json --fail-on-error=false > crd-owners.json; then
  echo "upgrade-check failed; see its error above" >&2
elif ! jq -e '.crdOwners.checked' crd-owners.json >/dev/null; then
  echo "CRD owners not checked: $(jq -r '.crdOwners.reason' crd-owners.json)" >&2
else
  jq -r '.crdOwners.findings[]? | [.name, .release, .namespace] | @tsv' crd-owners.json \
    | while IFS=$'\t' read -r crd release namespace; do
        live="$(kubectl --kubeconfig "${KCFG}" get crd "${crd}" -o json)" \
          || { echo "handover stopped at ${crd}" >&2; break; }
        owner="$(jq -r '(.metadata.annotations // {}) as $a
            | if .metadata.labels["app.kubernetes.io/managed-by"] == "Helm"
                 and ($a["meta.helm.sh/release-name"] // "") != ""
              then "\($a["meta.helm.sh/release-namespace"] // "")/\($a["meta.helm.sh/release-name"])"
              else "none" end' <<<"${live}")"
        case " ${OLD_RELEASES} ${namespace}/${release} " in
          *" ${owner} "*) ;;
          *) echo "skipped ${crd}: owned by ${owner}, not by an earlier AICR release or the target" >&2; continue ;;
        esac
        patch="$(jq -c --arg release "${release}" --arg namespace "${namespace}" '{metadata: {
            resourceVersion: .metadata.resourceVersion,
            labels: {"app.kubernetes.io/managed-by": "Helm"},
            annotations: {"helm.sh/resource-policy": "keep",
              "meta.helm.sh/release-name": $release, "meta.helm.sh/release-namespace": $namespace}}}' \
            <<<"${live}")"
        kubectl --kubeconfig "${KCFG}" patch crd "${crd}" --type merge --patch "${patch}" \
          || { echo "handover stopped at ${crd}" >&2; break; }
      done
fi
```

The loop stops at the first CRD it cannot read or update, including one that changed between the read and the write. Run `upgrade-check` again against the same kubeconfig, and apply the target only once the section reads `Nothing changes hands`. A CRD that disappeared during the handover is not a finding there, so before you rerun, while `crd-owners.json` still holds the first report, check each CRD it named still exists with its new owner and the keep policy:

```bash
jq -r '.crdOwners.findings[]?.name' crd-owners.json | xargs -r kubectl --kubeconfig "${KCFG}" get crd \
  -o custom-columns='NAME:.metadata.name,NAMESPACE:.metadata.annotations.meta\.helm\.sh/release-namespace,RELEASE:.metadata.annotations.meta\.helm\.sh/release-name,POLICY:.metadata.annotations.helm\.sh/resource-policy'
```

It fails on a CRD that is gone. Every other row should show `keep` under `POLICY`, and under `RELEASE` and `NAMESPACE` the release and namespace the first report gave as `INSTALLED FROM` (`release` and `namespace` in `crd-owners.json`), except a CRD the loop skipped. `NAMESPACE` here is the release's namespace, read from its annotation; a CRD has no namespace of its own.

Do the ownership change under `flux` too, even though helm-controller would make it. Flux prunes the old HelmRelease without waiting for the new one, and helm-controller takes a CRD over only when the new release installs. If the old release is uninstalled first, it deletes a `NOT KEPT` CRD that still names it, with every object of its kind.

### The release that is left behind

A release the new bundle no longer contains is handled differently by each deployer. In the example above that release is `agentgateway-crds-post`.

| Deployer | What happens to the release |
|---|---|
| `helm`, `helmfile` | It stays on the cluster. `deploy.sh` and `helmfile apply` install and upgrade the releases in the bundle and uninstall none. |
| `flux`, `fleet` | It is uninstalled once its HelmRelease or bundle is gone. Fleet 0.10 and later mark every CRD they deploy `keep` unless the bundle sets `deleteCRDResources`, which AICR's does not, so a CRD Fleet installed reads `keep`. |
| `terraform` | `terraform apply` of the new bundle destroys it in the same run, possibly before the new release installs, and whether or not the CRDs were handed over. |

Before it is uninstalled, by you or by the deployer, confirm its manifest marks every CRD it carries with the keep policy. Under `terraform` that means before you apply the target. This prints each CRD in the release's manifest with its policy, and needs `yq` v4. The commands below use the `helm` deployer's names and read the cluster in `KCFG`, as the loop above does. Under `flux` change both: use the release name `OWNED BY` shows after the `/`, which helm-controller composes as `<targetNamespace>-<name>` and shortens with a hash when it is too long for Helm (here `agentgateway-system-agentgateway-crds-post`), and pass the bundle's Flux namespace as `--namespace` (`--flux-namespace` when the bundle was built, `flux-system` by default), not the namespace `OWNED BY` shows. helm-controller stores the release in its HelmRelease's namespace, and the command otherwise reports `release: not found`.

```bash
helm get manifest agentgateway-crds-post --namespace agentgateway-system --kubeconfig "${KCFG}" \
  | yq -r 'select(.kind == "CustomResourceDefinition")
      | [.metadata.name, .metadata.annotations["helm.sh/resource-policy"] // "NOT KEPT"]
      | @tsv'
```

It reads top-level documents only. A CRD inside a `kind: List` document gets no line, and nothing on it protects it: Helm reads the keep policy from top-level documents and deletes a list's items with it. AICR's manifests use no lists. If your own `manifestFiles` put a CRD in one, move it into its own document with the keep policy and upgrade the old release with that file before the release goes. Applying it with `kubectl` is not enough, because the release's stored manifest still holds the list. Then run the check again: the CRD should now get a line that reads `keep`. That upgrade also stamps the old release's ownership back on the CRD, which undoes the handover, so run the handover loop and `upgrade-check` again before you apply the target. If every CRD reads `keep`, the uninstall leaves the CRDs in place on every Helm version:

```bash
helm uninstall agentgateway-crds-post --namespace agentgateway-system --kubeconfig "${KCFG}"
```

A CRD that reads `NOT KEPT` is deleted by the uninstall unless it names another release by then, and then only Helm 4.3 or later leaves it, including the Helm that helm-controller 1.7 and later and Fleet 0.17 and later embed. So before the release goes:

- A `NOT KEPT` CRD the handover covered survives on Helm 4.3 or later, helm-controller 1.7 or later and Fleet 0.17 or later. An older Helm, helm-controller or Fleet, and Terraform, delete it.
- A `NOT KEPT` CRD the handover did not cover, because the target does not install it, is deleted on every version, with every object of its kind. Uninstall only if that is what you want.

These behaviours were observed on Helm 3.22.2, 4.0.0, 4.2.0, 4.2.1, 4.3.0 and 4.3.2, Flux 2.10.1 (helm-controller 1.7.2), Fleet 0.17.0, helmfile 1.4.5 and Terraform 1.16.1 with the Helm provider 3.3.0.

Like the at-risk findings, these never fail the run. The section reads only the CRDs written out in a component's `manifestFiles` and `preManifestFiles`. It does not see a CRD an upstream chart ships or a CRD a Kustomize build produces. It reads top-level documents only and finds a CRD by its `kind` written out as plain text, so it does not see one inside a `kind: List` document or one whose `kind` is a template action or spelled with escape sequences. For a recipe target, or none, the manifest files are this `aicr`'s. For a bundle directory they are the bundle's own copies, and each release is the one the bundle's `bundle-info.yaml` records, so the answer is for the files and releases that bundle installs. A manifest file the bundle does not hold installs no CRD, which is the case for one whose render was empty when the bundle was built and for one the bundler left out, as it leaves out `dynamo-platform`'s A4X storage class when `a4xStorageClass.create` is false. A `flux` bundle holds the files unrendered, as helm-controller renders them at install time. A component whose `preManifestFiles` all rendered empty gets no `-pre` release, except under `flux`, which still writes one, and that installs no CRD either. The section reads `not checked`, with the reason, when no cluster is read, when no `--deployer` is given, under `argocd` and `argocd-helm`, for a recipe that names a manifest file this `aicr` does not have, a bundle built before `bundle-info.yaml` existed, a bundle built for a deployer other than the `--deployer` given, a bundle missing the folder of a release it records, and a manifest file that names a CRD and holds a template action, since which CRDs it installs is not known until it renders. None of the CRD files AICR ships holds one. A read that fails, such as a CRD list the kubeconfig may not make, gives `the check failed:` and the error. `--scan-cluster=false` turns this check off along with the at-risk scan, and the section says so.

## Acting on the report

Full flag and verdict reference lives in the [CLI reference](cli-reference.md#aicr-upgrade-check). What to *do*:

**`safe`:** nothing. Apply the new bundle.

**`manual`:** read the steps under the table. They are scoped to the deployer you named, and they are ordered. Check the `PRECONDITION` line first: it states a cluster state that must hold before you start, and it is prose for you to verify, not something the tool evaluates. Run the steps in order: the step named `apply` is where that component is applied. When several rows are `manual`, check each one's `PRECONDITION` and do each one's steps before `apply` first, then do every row's `apply` step, then each one's steps after `apply`. Before a row's steps after `apply`, confirm its component runs the new version: one command or sync does not always cover every component. A record without an `apply` step does not mark when to apply, so check the component's own upgrade guidance.

**`blocked`:** do not make this jump in one step. The report always names the boundary it stops at, and the detail block under the row says which of four things happened. The first of them comes with instructions; the other three deliberately do not.

**Blocked, and here is how to do it safely.** One record describes exactly your move, and its author marked it `blocked`, meaning it must not be done in a single step. That record's steps are under the row, scoped to the deployer you named, saying what to do instead: typically land on an intermediate version, do some work there, and continue. Read them the way you read a `manual` row, and re-run the check when you get there.

**Blocked because you would skip a boundary.** No single record describes your jump, so the check planned a route of two or more upgrades, or one of the upgrades on it is `blocked`. The report names where the first upgrade lands. When the records reach your target, `--format json` lists the whole route as `route`, and a `multiple-boundaries` row's explanation lists it too. Re-run the check with that version as the target. If it reports `safe` or `manual`, follow any steps it shows, apply, and re-run the check from there. Otherwise act on what it reports before applying anything.

**Blocked because nothing describes your starting version.** A boundary is in the way, but the records do not describe a route from where you are. Either no crossed record was written for your version, the records written for it lead only past your target, or the route lands on a version where no record continues. When your version is below the lowest one anybody has written a record for, the report names that earliest recorded starting point, or the first version above it when that floor is exclusive. No record assesses the move there either, so read the component's upstream release notes for that move before you apply it, then re-run. This takes precedence over skipping a boundary, however many boundaries or `blocked` records are in the way, because the first boundary is no place to land when nothing describes the hop to it either. Otherwise there is no recorded landing point to name, so the report asks for a record for the move or starting point it names.

**Blocked because your target is past what the record assessed.** Either the records along your route stop at a ceiling below your target, or your target is above the highest ceiling any of the component's records names. Whoever wrote the record with that ceiling cannot have read the migration notes for releases that did not exist yet, so it says nothing about the ground past that ceiling. Check the move to the ceiling the report names on its own. From below the floor of the record holding that ceiling, the check crosses its boundary and renders its steps when it is `manual`. Apply the move only when that check reports `safe` or `manual`, following any steps it shows, then re-run. From inside that record's `to`, the check crosses no boundary and reports `unknown`, so nothing assesses the move. Read the component's upstream release notes and decide, as for any `unknown` row. The other remedy is for someone to widen that record. When the record that stops your route is `blocked`, do not upgrade to its ceiling, which sits inside the range it forbids reaching in one step. Run the check the report names instead, for the move to that record's floor, or to a version in its `to` when that floor is exclusive, and follow its steps. When your current version is already at or past the ceiling, there is nowhere to stop, and the report asks instead for a record whose `from` admits your version.

The last three show **no** steps, and that is the point. The record carrying them describes a different move than the one you asked about, and running one migration's steps without the work that precedes them is how data gets destroyed.

Those last two cases are stricter than a tool that simply had no record for you, and the strictness is deliberate. `upgrade-check` is opt-in: nothing in `aicr recipe` or `aicr bundle` invokes it, so a check somebody chose to run should not also be quietly permissive. When a boundary is in the way and the records reach neither back to your starting point nor forward to your target, saying so is more useful than a verdict nobody authored for your situation.

**`unknown`:** AICR has nothing to tell you about this transition. That is a gap in its data, not a verdict of safe, and it always fails the run. Read the component's own upstream release notes and decide for yourself. Four different things produce it, and they differ in what would close the gap:

- **No record at all** (`no-record`). Nobody has assessed this component. Consider [authoring the first record](../contributor/upgrade-records.md) so the next operator does not repeat the work.
- **A record exists but is silent here** (`no-boundary-crossed`). Somebody has assessed this component, but wrote no boundary in the range you are moving through. Decide whether one belongs there, and widen the record if it does.
- **The component's identity moved** (`identity-changed`). Its namespace, chart, source, kustomize path, deployment type, manifest files, pre-manifest files or object names changed. Records assess version boundaries, so none of them assesses a relocation, a replacement or a rename. See [When a component moves namespace](#when-a-component-moves-namespace) and [When a component's objects are renamed](#when-a-components-objects-are-renamed).
- **You are rolling back** (`downgrade`). See below: this one can never become known.

The difference from `blocked` is worth holding onto. `blocked` means AICR has something to tell you and a version to stop at, so read it and act on it. `unknown` means AICR has nothing, so the investigation is yours. Neither is permission to proceed.

**`unversioned`:** one side's version is not comparable, so no boundary can be classified at all. Pin something comparable and re-run.

A component that appears on only one side is reported too. An added component is simply installed. A **removed** component stays installed: AICR dropping a component from a recipe says what AICR now ships, not that your running workload should be torn down. Removing it is your call.

## When a component moves namespace

The check compares two axes, not one. Beside the version it compares each component's identity: the namespace each artifact resolves for it, its chart, source, path, deployment type and manifest sets, and the values that name the objects its chart owns. This section covers the namespace; [object names](#when-a-components-objects-are-renamed) have their own below.

The reason is at the top of this page. You regenerate the recipe from scratch on every AICR upgrade, and a component's namespace comes from `recipes/registry.yaml` in the binary doing the regenerating. If a default namespace moved between the two AICR releases, the new recipe names the new namespace. Helm cannot move a release between namespaces, so applying the resulting bundle does not relocate anything. What it does instead depends on what the chart owns, and neither outcome is one you want: it either installs a **second copy** of the component beside the one already running with nothing reconciling the two, or it **fails outright** partway through the bundle. Both are covered below. A version-only comparison reports the move as no change at all, which is why the check used to pass it in silence.

Two shapes of row come out of this:

- **The component held its version and moved anyway.** You get a row where you previously got none: change kind `identity`, verdict `unknown`, reason `identity-changed`. It fails a strict run.
- **The component moved on both axes in one hop.** The relocation is carried on the version row, and a `safe` verdict there is **withdrawn** to `unknown`. The record assessed a version boundary; nobody asked its author about a relocation, and reading a claim about one axis as evidence about the other is exactly the false confidence a wrong `safe` buys. Any other verdict is left as it was, because it already stops the run and already sends you to the row.

`unknown` rather than `blocked` is deliberate. A `blocked` verdict is an author's judgement recorded against a version boundary, and the record vocabulary has no way to express one about where a release lives, so no author can record it here. The gap is in what the vocabulary covers, not in somebody's diligence.

### What applying the moved bundle actually does

Whether you get a second copy or a hard failure turns on whether the chart owns **cluster-scoped** resources, because those carry Helm ownership annotations naming the release's namespace.

A chart whose resources are entirely namespaced has nothing to collide over. The install into the new namespace succeeds and you get the second copy described above.

A chart that ships cluster-scoped resources, CRDs most commonly, cannot have them adopted by a release in a different namespace. Helm refuses before creating anything:

```text
Error: unable to continue with install: CustomResourceDefinition
"deploymentpolicies.skyhook.nvidia.com" in namespace "" exists and cannot be
imported into the current release: invalid ownership metadata; annotation
validation error: key "meta.helm.sh/release-namespace" must equal "nodewright":
current value is "skyhook"
```

This is the better of the two outcomes: the running component is untouched, there is no second operator and no competing reconcilers. But three things are worth knowing before you meet it at three in the morning:

- **The bundle applies partially.** Components ordered before the relocated one are already upgraded when the failure hits, so the cluster is left in a mixed state. Re-running after you fix the cause is safe, since every component's install is `helm upgrade --install`.
- **The error names nothing you can act on.** It talks about ownership annotations, not about namespaces moving, not about AICR, and not about this page. Seeing `must equal "<new-namespace>": current value is "<old-namespace>"` is the tell that you are in this situation.
- **It depends on the deployer reaching Helm.** `helm`, `helmfile`, Terraform's `helm_release`, and Flux `HelmRelease` all perform this ownership validation. A deployer that renders manifests and applies them directly does not, so it is not protected by this check.

Either way the fix is the same, and `upgrade-check` flags the move before you apply anything: pin the namespace with `--inherit-from`, below, or move the release deliberately and re-run the check.

Structured output carries the move alongside the verdict, on both shapes of row:

```json
"identityChanges": [
  { "field": "namespace", "from": "phi-system", "to": "nvidia-phi-system" }
]
```

`field` is one of `namespace`, `type`, `chart`, `source`, `path`, `manifestFiles` or `preManifestFiles`. For the two file sets, `from` and `to` hold the whole sorted sets joined by commas.

Acting on it is its own piece of work, not an upgrade step: move the release deliberately, then re-run the check. Or take the relocation out of the hop entirely, below.

## When a component's objects are renamed

Half the components in the registry pin the names of the objects their chart creates, with `fullnameOverride` or `nameOverride` in their values file. Those two values are what Helm's `chart.fullname` and `chart.name` templates read, so they *rename* objects rather than reconfigure them: they change what a component's Deployment, ServiceAccount, Service and webhook configurations are called, where every other value changes how it behaves.

**Those two keys are the whole of what is compared, at any depth.** A chart can also name an object it owns through a value of its own — `serviceAccount.name` is the common one — and that produces no row. So a clean report means neither override key moved, not that nothing was renamed. Widening the set is not obviously right either: the paths differ per chart, and a comparison that guessed at them would report ordinary configuration changes as renames.

Edit or remove one and every object the chart owns is renamed at once. Helm applies that as delete-and-recreate, so expect a service gap, and an orphan for anything referenced by name or not owned by the release. It is worse where the moved key changes the selector labels of an object whose name does not change, for example `nameOverride` moving while `fullnameOverride` is pinned: `spec.selector` is immutable, so the upgrade fails outright rather than replacing anything. A key that renames the object as well, such as `nameOverride` with no `fullnameOverride` in the standard scaffold, is plain delete-and-recreate with no error. Which you get is a property of the chart, so check the chart before you assume.

The worked example is `nodewright-operator`. Its values pin `fullnameOverride: skyhook-operator`, and that single line is the only thing holding its objects at stable names across the upstream `skyhook` → `nodewright` chart rename: upstream's `chart.fullname` falls back to `.Chart.Name`, which the rename changes. Dropping the line as a tidy-up renames the lot.

These moves report on the same rows and with the same verdicts as a namespace move, and `field` carries the dotted value path rather than `namespace`:

```json
"identityChanges": [
  { "field": "fullnameOverride", "from": "skyhook-operator", "to": "" },
  { "field": "grafana.fullnameOverride", "from": "grafana", "to": "kps-grafana" }
]
```

An empty `from` or `to` means the name appeared or disappeared, which is a rename either way: a chart with no `fullnameOverride` names its objects after itself. This is the opposite of how the namespace axis reads an empty value, and deliberately so — an absent namespace is a fact the artifact did not record, while an absent object name is a fact it did.

**This axis needs a bundle on the `--from` side.** A resolved recipe records `valuesFile` as a *path*, resolved against whichever binary reads it, so comparing two recipe files would read today's values twice and see nothing move. Only a bundle writes the merged result down, in the per-release `values.yaml` four deployers emit and the HelmRelease `spec.values` flux inlines. When the source cannot supply them the report says so once, above the table, rather than reporting that nothing moved:

```
  Object names were not compared: a recipe file records its values by
  reference, not by value, so it does not state the object names it deployed
  with. Compare against the bundle directory instead
```

`--format json` carries the same fact as `objectNamesCompared` and `objectNamesSkipped`. A bundle built before AICR stamped `bundle-info.yaml` reports its own reason: there is no record locating the values it installed.

## Pinning the namespaces you already deployed into

Regenerating from scratch is what introduces the move, so the way to avoid it is to tell the new recipe where the old one put things:

```shell
aicr recipe --service eks --accelerator h100 --intent training \
  --inherit-from ./old-bundle -o new-recipe.yaml
aicr upgrade-check --from ./old-bundle --to new-recipe.yaml --deployer helm
```

`--inherit-from` takes the bundle directory you deployed, which is read through the `recipe.yaml` every deployer writes at the bundle root, or failing that the recipe you deployed from. The resolved recipe keeps that artifact's namespace, chart name, source, kustomize path, manifest file set and pre-manifest file set. Everything else, version pins and values included, comes from the new binary as usual. A file set the prior artifact lists is restored whole, so a file the registry dropped is kept and a file the registry added is left out. A set the prior artifact leaves empty is not restored, so a file the new release adds is kept. A component whose deployment type changed between Helm and Kustomize keeps only its namespace, since no chart, source, path or manifest set carries across that flip, and `upgrade-check` reports the type move. The relocation rows then disappear from the check, leaving the version axis to be assessed on its own.

**Keep only namespaces.** Add `--inherit=namespace` to preserve each matching component's deployed namespace while taking its chart, source, path, manifest sets and object names from the new release:

```shell
aicr recipe --service eks --accelerator h100 --intent training \
  --inherit-from ./old-bundle --inherit=namespace -o new-recipe.yaml
aicr upgrade-check --from ./old-bundle --to new-recipe.yaml --deployer helm
```

Health-check namespaces follow the inherited namespace. New manifests remain included, and a chart can move to its new repository without moving the installed namespace. Other identity changes still appear in `upgrade-check`; assess them before applying the bundle. This mode reads only the bundle's `recipe.yaml`, so it does not require the recorded values used to inherit object names.

Omitting `--inherit`, or specifying `--inherit=all`, keeps the full inheritance behavior described above and below. Both modes use the newly resolved versions and general configuration. `--inherit` requires `--inherit-from` and accepts only `all` or `namespace`.

**Chart and source are pinned beside the new version.** The chart name and source come from the prior artifact while the version pin comes from the new binary, and nothing checks that the old source serves the new version. If a release moves a chart to a new repository and pins a version published only there, install fails against the inherited source. In that case use `--inherit-from ./old-bundle --inherit=namespace` to keep the deployed namespaces while adopting the new chart location, and let `upgrade-check` report the other identity changes.

**Object names are pinned too, from a bundle.** Given a bundle directory, the flag also carries forward the `fullnameOverride` and `nameOverride` values that bundle installed with, so a values-file edit in the new AICR release does not rename a running release's objects. It writes an override *only where the inherited name differs* from what the new binary resolves, so a steady-state inherit adds nothing to the recipe and an override appears exactly where a rename was prevented:

```yaml
  - name: nodewright-operator
    namespace: skyhook
    overrides:
      fullnameOverride: skyhook-operator
```

Only those two keys are carried, never arbitrary values. Inheriting general configuration would freeze a component against registry updates you do want; these are different because they name objects rather than configure them. A name the new values *add* where the prior bundle pinned none is written as an explicit null, because letting it apply would rename the running objects just as surely.

**The health check follows a pinned `fullnameOverride`.** When the prior bundle and the new values both set a component's `fullnameOverride`, the component's health check is rewritten to assert the inherited names. An asserted resource named after the fullname, or after the fullname plus a hyphenated suffix such as `<fullname>-webhook`, is renamed. Labels and the check's own name are left alone. Any other pin is logged as a warning naming the component and field, because the check may still assert the current names. That covers a `nameOverride` pin, and a pin where either side sets no override, since the chart then derives the name from the release.

Inheritance also logs a warning for each value, and each other component's health check, that still contains the current name outside an image or namespace field. These are not rewritten, because a name inside a URL or a flag cannot be told apart from a coincidental match. Treat each one as a possible reference, and override it to the inherited name only if it addresses the pinned object.

A recipe file cannot supply this half: it records `valuesFile` as a path, so its values are whatever the reading binary ships. Passing one still pins namespaces, and logs a warning that object names were left alone. Pass the bundle directory to get both.

**Inheriting from a bundle older than v0.22.0 works only for `helm`.** Writing `recipe.yaml` for *every* deployer landed in v0.22.0; before that only the `helm` deployer wrote one. So a bundle built by v0.21.1 or earlier with `helmfile`, `argocd`, `argocd-helm` or `flux` has no `recipe.yaml` at its root, and pointing `--inherit-from` at it is rejected:

```text
[INVALID_REQUEST] <path> is a directory with no recipe.yaml in it, so it is
neither a recipe nor a bundle
```

This is the one upgrade where it bites, because the artifact you are inheriting *from* is by definition built by the older release. Pass the recipe file you generated instead, which every version writes. From a v0.22.0 bundle onward, either works. Note that falling back to the recipe costs you the object-name half above, so a component whose `fullnameOverride` moved in the same hop needs the rename performed deliberately.

The same is true of a `helm` bundle built before v0.22.0, which `--inherit-from` *does* accept. It carries no `bundle-info.yaml` (that record first shipped in v0.22.0), so it pins and compares namespaces only, and logs a warning that object names were left alone; perform any object-name change deliberately. This is the hop existing `skyhook`-era installs take.

A component the prior artifact does not name keeps the registry default, because as far as that artifact knows it is a first deploy. Two cases land there and are worth telling apart: a component the new AICR release adds, which genuinely is a first deploy, and a component you excluded at bundle time with `--set <component>:enabled=false`, which a bundle's `recipe.yaml` records post-filter and therefore does not carry. Inheriting from a filtered bundle gives the excluded components registry defaults. Inherit from the recipe rather than the bundle if you want them pinned.

The flag fails closed rather than quietly resolving as a first deploy. A path that does not exist, a directory with no `recipe.yaml` in it, and a `cm://` URI (not supported yet) are each rejected with `INVALID_REQUEST`. So is an artifact resolved for a different service, accelerator, intent or OS than the new recipe, because same-named components differ across them. A dimension either side leaves unset or `any`, and the platform and node count, are not compared.

`aicr query` and `aicr mirror list` carry both flags, because all three share `aicr recipe`'s resolution flags. The REST API does not: `--inherit-from` names a path on the machine running the CLI, so it is CLI-only for now, as `aicr recipe --snapshot` and `--data` already are.

## Gateway API CRDs ownership handover

Bundles before the `gateway-api-crds` component installed the Gateway API and Inference Extension CRDs as manifests of `agentgateway-crds`, owned by its post release: `agentgateway-crds-post` in the component's namespace (`agentgateway-system` unless an overlay changed it), or `<namespace>-agentgateway-crds-post` under Flux, which names a release `<targetNamespace>-<name>`. Bundles with the component install them from their own release, and the old post release is no longer rendered. A cluster installed the old way needs this handover once, before it applies a bundle with `gateway-api-crds`. `upgrade-check --from` the deployed bundle or its recipe catches it: the `agentgateway-crds` row shows its `manifestFiles` going to `(none)` with verdict `unknown`, and the check exits non-zero. `--from cluster` does not show the move in its component rows, because it takes component identities from the target, but its `CRD OWNERS` section lists each of these CRDs with the old post release under `OWNED BY`; see [CRDs another release owns](#crds-another-release-owns).

What applying the new bundle does to the old post release depends on the deployer. `helm` and `helmfile` leave it in place. Terraform destroys it and a pruning Flux Kustomization deletes its HelmRelease; each of those uninstalls the release. An uninstall deletes every CRD the release's stored manifest does not mark `keep`, and every Gateway, HTTPRoute, GRPCRoute and InferencePool on the cluster with them. Helm 4.3 and later, including the Helm in helm-controller 1.7 and later, also leave a CRD that names another release by then, which step 2 arranges; the Helm provider 3.x that Terraform bundles use embeds Helm 3 and does not. Fleet deletes its bundle, which uninstalls the release too, but Fleet 0.10 and later mark every CRD they deploy `keep` unless the bundle sets `deleteCRDResources`, which AICR's does not, so the stored manifest keeps them. Argo CD prunes its Application, which leaves the CRDs, cascading or not: Argo CD never deletes a CRD when it deletes an Application. A sync that prunes a CRD does delete it, unless the live CRD carries `Prune=false`.

If you resolve the new recipe with `--inherit-from` the deployed bundle, add `--inherit=namespace`. The default, `--inherit=all`, restores the prior artifact's manifest set onto `agentgateway-crds`, and this release no longer ships those files, so `aicr bundle` stops with `INVALID_REQUEST` naming `components/agentgateway-crds/manifests/gateway-api-crds.yaml`. Namespace mode keeps each component's deployed namespace and takes manifest sets from the new release. It also takes object names from the new release, so it does not keep a `fullnameOverride` the old bundle pinned; see [When a component's objects are renamed](#when-a-components-objects-are-renamed).

**1. Confirm the retention guards are in the old release's stored manifest.** Helm decides what an uninstall keeps from the manifest stored with the release, not from the live objects, so annotating the CRDs with `kubectl` does not protect them. The guards reach the stored manifest when a bundle carrying them is applied while the post release still owns the CRDs. v1.3.0 is the first release that carries them, so apply a v1.3.0 bundle of the same recipe before the release that moves the CRDs. A later release that still installs them under `agentgateway-crds` works too; a security hotfix of an older minor, such as 1.1.x, does not. v1.2.0 and earlier guard only `inferencepools.inference.networking.x-k8s.io`.

```bash
# The namespace recorded for agentgateway-crds in the deployed bundle's recipe.yaml;
# agentgateway-system unless an overlay changed it.
NS="agentgateway-system"
RELEASE="agentgateway-crds-post"  # flux: "${NS}-agentgateway-crds-post"
STORE_NS="${NS}"                  # flux: flux-system
KCFG="${KUBECONFIG:-${HOME}/.kube/config}"   # one file: aicr and kubectl must read the same cluster
helm get manifest "${RELEASE}" --namespace "${STORE_NS}" --kubeconfig "${KCFG}" \
  | yq -r 'select(.kind == "CustomResourceDefinition")
      | [.metadata.name, .metadata.annotations["helm.sh/resource-policy"] // "NOT KEPT"] | @tsv'
```

This needs [yq](https://github.com/mikefarah/yq) v4. It prints one line per CRD in the release: 10 of them, or 11 on RKE2 recipes, and each must end in `keep`. A line ending in `NOT KEPT` means the cluster never applied v1.3.0 or a later guarded release: apply a v1.3.0 bundle of the same recipe first, then continue. Read the lines, not a count of the annotation: a count depends on how the stored manifest quotes the value, and it cannot say which CRD is missing it. Argo CD reads its guard off the live object, and that bundle puts it there too. Under Argo CD, list the guard on the live CRDs instead:

```bash
kubectl --kubeconfig "${KCFG}" get crd -o json | jq -r '.items[]
  | select(.spec.group | test("^(gateway|inference)\\.networking\\.(x-)?k8s\\.io$"))
  | ((.metadata.annotations["argocd.argoproj.io/sync-options"] // "")
      | split(",") | map(gsub("^\\s+|\\s+$"; ""))) as $opts
  | [.metadata.name,
     (if ($opts | index("Delete=false")) != null and ($opts | index("Prune=false")) != null
      then "guarded" else "NOT GUARDED" end)]
  | @tsv'
```

Each of the ten Gateway API and Inference Extension CRDs the bundle installs, and `tlsroutes.gateway.networking.k8s.io` on RKE2 recipes, must read `guarded`. `Prune=false` is the guard that protects a CRD: it stops a sync from pruning it. `Delete=false` only keeps a resource when its Application is deleted, which Argo CD never does to a CRD anyway, but the bundle sets both and the check reads both. Stop if any of them reads `NOT GUARDED`. A CRD in these groups that this bundle does not install may be listed too and can be ignored.

If `helm get manifest` reports `release: not found`, check the bundle the cluster was installed from. A `--vendor-charts` bundle from before v0.20.0 injected the CRDs into the `agentgateway-crds` chart as `post-install` hooks, which Helm leaves in place on uninstall, so nothing deletes them: skip to step 2. The report shows them under `OWNED BY` as `(no Helm release)`, and the loop skips them. Run it once as written: it saves `crd-owners.json` and names each CRD it skipped. Then check that every CRD the report lists with no release is a Gateway API or Inference Extension CRD. This must print nothing:

```bash
jq -r '.crdOwners.findings[]? | select((.liveRelease // "") == "") | .name
  | select(test("\\.(gateway|inference)\\.networking\\.(x-)?k8s\\.io$") | not)' crd-owners.json
```

A CRD it prints has no owner for another reason: resolve that first, as [Hand the CRDs over](#hand-the-crds-over) says, and check again. Once it prints nothing, add `none` to `OLD_RELEASES` and run the loop again, which adopts the unowned CRDs into the new release. The check comes first because with `none` in `OLD_RELEASES` the loop takes over every listed CRD that names no release. See [Produce an offline (vendored) bundle](bundling.md#produce-an-offline-vendored-bundle) for that older layout.

**2. Hand the CRDs over to the release that will own them** (Helm-based deployers only; Argo CD runs no Helm ownership check and skips this step). Run the loop in [Hand the CRDs over](#hand-the-crds-over) with the new recipe or bundle as `--to`, and set `OLD_RELEASES` to the old post release written as the report's `OWNED BY` column shows it: `agentgateway-system/agentgateway-crds-post` under `helm` unless an overlay changed the namespace. If you edited the `KCFG` line in step 1, edit the loop's the same way. The report names, for each CRD, the release the new bundle installs it from, under every deployer, and lists `tlsroutes.gateway.networking.k8s.io` too on RKE2 recipes, so the loop needs no CRD list or release name of its own. Apply the bundle only once `upgrade-check` reads `Nothing changes hands`.

**3. Apply the bundle.** The new release adopts the CRDs, and Terraform, Flux, Fleet and Argo CD remove the old post release without deleting them. With `helm` or `helmfile` the old release stays behind; once step 1 holds, `helm uninstall agentgateway-crds-post --namespace "${NS}" --kubeconfig "${KCFG}"`, with `NS` and `KCFG` from step 1, removes it and keeps the CRDs; see [The release that is left behind](#the-release-that-is-left-behind). Do not `kubectl delete` these CRDs at any point: neither guard covers an explicit delete.

Confirm the handover with `kubectl --kubeconfig "${KCFG}" get crd gateways.gateway.networking.k8s.io -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}'` and `kubectl --kubeconfig "${KCFG}" get gateways,httproutes -A`, which should list what was there before.

## Gating a pipeline

`upgrade-check` exits non-zero by default when any component needs attention, so a pipeline can consume the result without parsing output:

```shell
aicr upgrade-check --from old-recipe.yaml --to new-recipe.yaml --deployer argocd
```

Add `--fail-on-error=false` to report without gating. The report prints in full either way; the exit code is orthogonal to it.

Anything other than `safe` exits non-zero, `unknown` included. Adopting this as a hard gate today will fail on most comparisons, because records are still being authored (see **Coverage starts near zero** below); `--fail-on-error=false` plus the JSON payload is the usable shape until coverage grows.

Both a bad invocation and a failing check exit `2`. To tell them apart, write JSON and branch on the payload:

```shell
aicr upgrade-check --from old.yaml --to new.yaml --deployer argocd \
  --format json --output report.json --fail-on-error=false
jq -e '.summary.failing == 0' report.json
```

## Rolling back

Point the check the other way:

```shell
aicr upgrade-check --from new-recipe.yaml --to old-recipe.yaml --deployer helm
```

Records are **directional**. A record describing a forward upgrade never applies in reverse, so a downgrade reports `unknown`, never `safe`. That is deliberate: undoing a migration is rarely the same work as doing it, and a CRD deleted on the way up does not come back on the way down.

**A downgrade always fails the run**, whatever the versions are and whatever records exist. It is the one `unknown` that can never become known: the well-formedness rules reject every reverse record, so no amount of authoring closes it. It is reported as `unknown` rather than `blocked` because `blocked` names an intermediate version to stop at, and you cannot partially roll back.

So a rollback needs human review before you run it. Read the component's own downgrade guidance, and if you accept the risk deliberately, `--fail-on-error=false` gives you the report without the gate.

## What this does not cover

- **An artifact comparison reads no cluster state.** Nothing is inspected, deployed or modified. (A `cm://` path is an artifact location like a file path, so reading or writing one does contact that cluster's API for the ConfigMap itself.) If your cluster has drifted from the recipe you think you deployed, the check compares the artifacts you gave it, not reality. [Ask the cluster](#what-is-actually-running-here) when that is the question.
- **The cluster read is a read of declarations, not of live state.** A Helm release answers only from a newest revision that reached `deployed`, and an Argo CD `Application` only from a revision its sync status or history shows was synced, never from the pin it is configured to reach. An upgrade that is still pending, or failed, therefore never reads as made: under Argo CD it reads at the last synced revision, or as `unversioned` if there is none, and under Helm it reads as `unversioned`. A hand-edited resource changes neither, so the read is authoritative about installed versions and silent about everything else. It also reports no namespace or object-name move, having neither to compare.
- **Argo CD bundles built with `--vendor-charts` read as `unversioned`.** Vendoring turns every chart into a path-based `Application`, which carries no payload version anywhere in the cluster, so every component reads `unversioned` and a strict run always fails. Compare the vendored bundle as an artifact instead: `--from <bundle>`.
- **Under Argo CD, only `https://kubernetes.default.svc` counts as this cluster.** That is Argo CD's in-cluster address. An `Application` is read as installed here only when its destination server is that address or its destination name resolves to it, through a cluster Secret or as the built-in `in-cluster`. One that reaches this cluster by any other address, such as its external API endpoint, is counted as `remote`, and its component reads "added", which carries no verdict and does not fail a strict run. The child `Application`s AICR generates use the in-cluster address unless [`--argocd-destination-server`](cli-reference.md#argo-cd-deployer-options) names another.
- **You still name the deployer.** A bundle records the deployer that built it in [`bundle-info.yaml`](bundling.md). `upgrade-check` reads that file only to locate release values and does not take the deployer from it yet, so `--deployer` is required whenever a component carries steps, even when reading a bundle, and unconditionally when reading the cluster.
- **Coverage starts near zero, so expect red.** Only a few components ship a record today, so most transitions report `unknown` and the check exits non-zero on most comparisons. Absence of a record is absence of assessment, and the tool says so rather than rounding it up to approval. This is a coverage problem with an owner ([#2535](https://github.com/NVIDIA/aicr/issues/2535) makes a record mandatory for every pin bump), and it shrinks as records land. Use `--fail-on-error=false` for the report without the gate in the meantime.
- **A namespace move is seen only when both artifacts state one.** An empty namespace is read as a fact the artifact did not carry, not as a move to or from the default, so a component that *gains* or *loses* an explicit namespace between the two artifacts produces no relocation row at all. Reading it the other way would report a move nobody performed for every component the moment one of the two artifacts stopped carrying the field. The same holds for chart, source and path. The manifest and pre-manifest file sets are the exception. Each is compared as a set, so a set that empties is a move. Object names are another, read the opposite way to the scalar fields, and [that section](#when-a-components-objects-are-renamed) says why. The release name is not compared, because it is derived from the component name.
- **Object names need a bundle on the `--from` side**, for the reason given in [that section](#when-a-components-objects-are-renamed). With a recipe file or `--from cluster` there, the object names are not compared and the report says so; it does not report that nothing moved.
- **The object-name comparison covers `fullnameOverride` and `nameOverride` only.** A chart that names an object through some other value of its own, such as `serviceAccount.name`, produces no row when that value moves.
- **A pinned object name is carried into the component's health check only for `fullnameOverride`.** When `--inherit-from` holds a component at an old name, any other component's hardcoded reference to that name, and any value derived from it, still come from the new release. Inheritance logs a warning for each one it finds and for each health check it could not rebind, as described in [Pinning the namespaces you already deployed into](#pinning-the-namespaces-you-already-deployed-into).
- **`--dynamic` values are not all visible.** A flux release that takes `--dynamic` values through `spec.valuesFrom` withdraws the object-name axis instead of guessing, and pins no names from that bundle. An `argocd-helm` bundle moves `--dynamic` paths into its root chart values, which nothing in the bundle records, so a dynamic name key there reads as unset ([#3025](https://github.com/NVIDIA/aicr/issues/3025)). Avoid putting a name key under `--dynamic` on `argocd-helm`.
- **Records are human assertions.** A `safe` verdict names what verified it, but it is somebody's reading of the migration notes plus a test lane, not a proof.

## See Also

- [`aicr upgrade-check` reference](cli-reference.md#aicr-upgrade-check)
- [Upgrade Notes](component-catalog.md#upgrade-notes): per-component migration prose, including the ones with no record yet
- [Upgrading components that own CRDs](component-catalog.md#upgrading-components-that-own-crds), covering how each deployer handles CRDs on upgrade and the manual CRD-apply command
- [Authoring transition records](../contributor/upgrade-records.md): for whoever bumps the pin
- [Generating Bundles](bundling.md): including the DRA driver eviction caveat, which is upgrade-relevant and predates this check
