# CIR-0003: Download peer kubeconfigs fresh each cycle

## Intent

Make sure a cluster always ends up with its peers' current kubeconfigs, also when several clusters restart keess at the same moment. See [issue 195](https://github.com/powerhome/keess/issues/195). Before this, a cluster could keep a peer's outdated file until one of the two pods was restarted, and the peer rejected its credentials.

Covers `extra/kubeconfig-reloader.sh` and `extra/kubeconfig-reloader_test.sh`.

## Behavior

- GIVEN a peer file that changed in the bucket but has the same size and a timestamp no newer than the local copy, WHEN the next cycle runs, THEN the local copy is replaced.
- GIVEN a peer whose file was removed from the bucket, WHEN the next cycle runs, THEN the peer is dropped from the merged kubeconfig.
- GIVEN a download that fails, fully or for one file, WHEN the cycle runs, THEN the last complete copy stays in use and the reloader logs it.
- SHOULD NOT change: peer files are still validated and rebuilt before the merge, and a downloaded file with the local cluster's name is still ignored.

## Constraints

`s5cmd sync` downloads a file only if its size differs or the bucket's copy is newer than the local one. The credentials in these files belong to the keess pod, so every restart produces a new file, often with the same size. Timestamps have a resolution of one second, so an old file downloaded in the same second as the new upload looks up to date.

The retry from CIR-0002 can't fix this case, because it retries with the credentials it already has.

If the merged kubeconfig loses a peer, keess drops that peer's client. An empty download directory would disconnect every peer.

## Decisions

- Every cycle downloads all files with `s5cmd cp` into a new directory, which replaces the old one only if the whole download succeeded. The files are about 3 KB each, so the extra traffic is small.
- Rejected: deleting the local files before `s5cmd sync`, considered by an agent, because a storage outage would then disconnect every peer.
- One failing file holds back the updates of all peers until it can be read again. Accepted, because all files share one bucket and one set of credentials, so they normally fail together.
- The upload at startup also uses `cp`, so it never depends on that comparison.

## Confirmation

`extra/kubeconfig-reloader_test.sh` covers the three cases above. After a rollout that restarts several clusters at once, `keess_remote_initialization_failed` is `0` for every peer after the next reload.

## Date

2026-12-31
