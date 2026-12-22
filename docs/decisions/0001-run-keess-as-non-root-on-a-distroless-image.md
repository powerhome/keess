---
status: "accepted"
date: 2026-12-22
decision-makers: Felipe Peiter
---

# Run keess as a non-root user on a distroless image, with its kubeconfig outside /root

## Context and Problem Statement

The keess controller image (`Dockerfile`) was Alpine-based, ran as root and shipped a shell and package manager. The chart (`chart/values.yaml`, `chart/templates/deployment.yaml`) set no `securityContext` and read the remote-cluster kubeconfig from `/root/.kube/config`. keess holds cluster-wide write access to Secrets, ConfigMaps and Services, so its container should give as little as possible to anything that runs inside it. What runtime contract should the keess container have?

Covers: `Dockerfile`, `chart/values.yaml` (`securityContext`, `kubeConfigPath`), `chart/templates/deployment.yaml`, `tests/helm-values.yaml`, `Makefile` (`docker-run`, `local-docker-run`). Does not cover `Dockerfile.kubeconfig-reloader`, which needs a shell, `kubectl`, `s5cmd` and `yq`.

## Decision Drivers

* The controller is a single static Go binary (`CGO_ENABLED=0`) that needs no shell, no package manager and no writable filesystem.
* Least privilege for a process with cluster-wide Secret access.
* Pod Security Standards "restricted" compatibility for the controller container.
* Keep the kubeconfig reloader working, which still runs as root and writes `/root/.kube/config` in its own container.

## Considered Options

* Distroless `static:nonroot` base, hardened `securityContext` by default, kubeconfig at `/etc/keess/kube/config`
* Keep Alpine and add a non-root `USER` plus `securityContext`
* Leave the image as is and document the hardening as optional values

## Decision Outcome

Chosen option: "Distroless `static:nonroot` base, hardened `securityContext` by default, kubeconfig at `/etc/keess/kube/config`", because it removes the shell and package manager entirely and makes the restricted settings the default instead of an opt-in.

The kubeconfig has to move: distroless ships `/root` as `0700 root`, so a non-root process cannot read anything under it. The chart now mounts the static kubeconfig at `dir(kubeConfigPath)`.

### Consequences

* Good, because the controller container has no shell or package manager and runs as UID 65532 with a read-only root filesystem, no capabilities and no privilege escalation.
* Good, because the defaults meet the Pod Security Standards "restricted" profile for that container.
* Bad, because it is a breaking change: deployments that mount the kubeconfig at `/root/.kube` themselves (for example through `extraVolumeMounts` with the kubeconfig reloader) must move that mount to `/etc/keess/kube`, or set `kubeConfigPath` to match, in the same upgrade.
* Bad, because the image has no shell, so `kubectl exec` debugging needs an ephemeral debug container.
* Neutral, because the pod-level `podSecurityContext` stays empty: the reloader sidecar still runs as root.

### Confirmation

* `docker inspect` on the built image shows `User: 65532:65532`.
* `helm template chart` renders the hardened `securityContext` and the `/etc/keess/kube` mount.
* Verified in a kind cluster: static-kubeconfig mode, and a root-written `emptyDir` kubeconfig read by the non-root container (the reloader layout). Both connect, and namespace sync works.

## Pros and Cons of the Options

### Keep Alpine and add a non-root `USER`

* Good, because `kubectl exec` with a shell keeps working.
* Bad, because the shell and package manager stay in the image.
* Neutral, because it would still need the kubeconfig path change or a `/root` permission workaround.

### Document the hardening as optional values

* Good, because nothing breaks.
* Bad, because the defaults stay root with no restrictions, and most deployments never change defaults.

## More Information

Hardening of the reloader image (non-root, read-only filesystem) is left for a separate decision. Its script and the chart's credentials mount still assume `/root`.
