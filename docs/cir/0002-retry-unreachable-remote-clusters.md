# CIR-0002: Retry unreachable remote clusters

## Intent

Reconnect to a remote cluster that failed its first check (no answer, or credentials rejected) when the kubeconfig was loaded. See [issue 77](https://github.com/powerhome/keess/issues/77). Before this, keess tried each remote once per kubeconfig change, so a remote that was restarting at that moment stayed disconnected until the file changed again or keess restarted.

Covers `pkg/keess/kubeconfig_loader.go`. Documented in `docs/metrics.md` (`keess_remote_initialization_failed`).

## Behavior

- GIVEN a loaded kubeconfig with a remote that can't be reached, WHEN 30 seconds pass, THEN keess tries that remote again. If it still fails, keess waits 1, 2 and 4 minutes, then 5 minutes between tries, and keeps trying until it connects.
- GIVEN a remote being retried, WHEN the kubeconfig changes, THEN keess tries every remote again right away and the backoff starts over.
- GIVEN one unreachable remote and others connected, WHEN keess retries, THEN the connected clients are left alone.
- GIVEN a remote being retried, WHEN a new kubeconfig no longer has it, THEN keess stops retrying it.
- SHOULD NOT change: a context rejected by validation is not retried, since only a new kubeconfig can fix it.
- SHOULD NOT change: a remote that connected and goes down later keeps its client, which works again once the remote is back.

## Constraints

The kubeconfig reloader truncates and rewrites the kubeconfig every 60 seconds, even when nothing changed. Reading the file at an arbitrary moment can return an empty or partial file.

The synchronizers read the client map without its mutex. A failed retry never writes to the map; a retry that connects writes to it once.

## Decisions

- Retries use the config already in memory. Rejected: calling `LoadKubeconfig` from the timer, proposed by an agent, because it could read a half-written file, see it as a change and drop every client.
- Only unreachable remotes are retried. Rejected: clearing the stored hash so the next file event reloads everything, because one remote that stays down would make keess drop and rebuild every healthy client each minute.
- The wait grows to 5 minutes and stays there, so a remote that is down for long adds few error logs. The cost is that keess can take up to 5 minutes to notice it is back.
- Retries never stop. Rejected: giving up after a set number of tries and alerting, proposed in review, because an outage longer than the limit would need a keess restart again. The `KeessRemoteInitializationFailed` alert already fires when a remote stays disconnected for 5 minutes.
- The backoff is shared by all unreachable remotes and its limits are constants. A flag can be added if someone needs one.

## Confirmation

`TestKubeconfigLoader_RetriesUnreachableRemotes` and `TestKubeconfigLoader_RetryBackoff`. In a running cluster, `keess_remote_initialization_failed` returns to `0` at the next try, at most about 5 minutes after the remote comes back.

## Date

2026-12-30
