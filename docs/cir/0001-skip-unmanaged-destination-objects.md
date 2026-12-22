# CIR-0001: Skip destination Secrets and ConfigMaps that keess does not manage

## Intent

Stop keess from overwriting a Secret or ConfigMap it did not create. Before this change, syncing a source replaced any existing object with the same name in a destination namespace or cluster, even one keess never managed. This aligns Secrets and ConfigMaps with Services, which already skip unmanaged objects.

Covers `pkg/keess/secret_synchronizer.go` and `pkg/keess/configmap_synchronizer.go` (`createOrUpdate`), tested in `pkg/keess/unmanaged_target_test.go`.

## Behavior

- GIVEN a destination Secret or ConfigMap without `keess.powerhrg.com/managed: "true"`, WHEN a source with the same name syncs to its namespace or cluster, THEN keess logs a warning and leaves it unchanged.
- GIVEN a destination object keess created (managed label set), WHEN its source changes, THEN keess updates it as before.
- GIVEN no destination object, WHEN a source syncs, THEN keess creates it as before.
- SHOULD NOT change: orphan cleanup, which already lists only managed objects.

## Constraints

- Not visible in the diff: keess's ClusterRole lets it update Secrets and ConfigMaps in every namespace, so the sync loop's own checks decide which objects it touches.
- Objects someone copied by hand before keess started managing them stop receiving updates. Label them `keess.powerhrg.com/managed: "true"` to hand them to keess.

## Decisions

- Chosen: skip any unmanaged destination, the same rule `pkg/keess/service/service_synchronizer.go` already applies to Services.
- Rejected: an opt-in adoption annotation on the source, proposed by agent, because the decision to hand an object to keess belongs to whoever owns the destination. The managed label on the destination object already expresses that.
- Rejected: denying keess's own namespace or a list of system namespaces, proposed by agent, because it covers only the listed namespaces, while the same overwrite applies everywhere else.
- `HasChanged` keeps its managed-label check. It can no longer be reached for unmanaged objects, but keeping it mirrors `PacService.HasChanged` and keeps the diff small.

## Confirmation

- `TestSecretSync_UnmanagedTarget` and `TestConfigMapSync_UnmanagedTarget`.
- In prod: watch for the `Unmanaged Secret` / `Unmanaged ConfigMap` warnings after rollout. Each one is a name clash keess used to overwrite.

## Date

2026-12-22
