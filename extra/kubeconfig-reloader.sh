#!/usr/bin/env bash

# LOCAL_CLUSTER_NAME must be set

# valid_kubeconfig FILE succeeds only for a kubeconfig shaped like the one this script
# writes below: one cluster, user and context, all named after the file, with an https
# server, inline CA data and a static token. Anything else (plugins, file paths, extra
# contexts, names of other clusters) is rejected before the merge.
valid_kubeconfig() {
    local name
    name=$(basename "$1")
    [[ $name =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]] || return 1
    # Look at what kubectl would load: the first document, with aliases and merge keys resolved.
    F="$name" yq -e 'select(di == 0) | explode(.) |
        (.clusters | length) == 1 and (.users | length) == 1 and (.contexts | length) == 1 and
        .clusters[0].name == strenv(F) and
        .contexts[0].name == strenv(F) and
        .contexts[0].context.cluster == strenv(F) and
        .users[0].name == strenv(F) + "-keessServiceAccount" and
        .contexts[0].context.user == .users[0].name and
        (.clusters[0].cluster | keys | length) == 2 and
        (.clusters[0].cluster.server | test("^https://")) and
        (.clusters[0].cluster."certificate-authority-data" | tag) == "!!str" and
        (.users[0].user | keys | length) == 1 and
        (.users[0].user.token | tag) == "!!str"
    ' "$1" >/dev/null 2>&1
}

# rebuild_kubeconfig FILE prints a new kubeconfig holding only the checked values, so
# kubectl never parses the peer's own file and can't read it differently than yq did.
rebuild_kubeconfig() {
    F="$(basename "$1")" yq -o=json 'select(di == 0) | explode(.) | {
        "apiVersion": "v1",
        "kind": "Config",
        "clusters": [{"name": strenv(F), "cluster": {
            "server": .clusters[0].cluster.server,
            "certificate-authority-data": .clusters[0].cluster."certificate-authority-data"}}],
        "users": [{"name": strenv(F) + "-keessServiceAccount", "user": {"token": .users[0].user.token}}],
        "contexts": [{"name": strenv(F), "context": {
            "cluster": strenv(F), "user": strenv(F) + "-keessServiceAccount"}}]
    }' "$1"
}

# kubeconfig_paths LOCAL_FILE CONFIGS_DIR OUT_DIR prints the KUBECONFIG value to merge: the
# local file this script wrote, then a rebuilt copy of each valid peer. The bucket also holds
# this cluster's own upload, so a downloaded file with the local name is ignored. Only
# top-level files count; the reloader never uploads nested ones.
kubeconfig_paths() {
    local paths=$1 local_name configs=$2 out=$3 file name
    local_name=$(basename "$1")
    rm -rf "$out" && mkdir -p "$out"
    for file in "$configs"/*; do
        name=$(basename "$file")
        [[ -f $file && $name != "$local_name" ]] || continue
        if valid_kubeconfig "$file" && rebuild_kubeconfig "$file" > "$out/$name"; then
            paths="$paths:$out/$name"
        else
            printf 'Skipping invalid kubeconfig: %q\n' "$name" >&2
        fi
    done
    echo "$paths"
}

# download_peers CONFIGS_DIR replaces CONFIGS_DIR with a fresh copy of the bucket. Not `s5cmd
# sync`: it skips a file whose size matches and whose local copy isn't older, so a token
# rotated in the same second as the last download would never arrive (CIR-0003). If the
# download fails, the last copy stays, or keess would drop every peer.
download_peers() {
    local configs=$1 new=$1.new
    rm -rf "$new" && mkdir -p "$new"
    if s5cmd --endpoint-url "$S3_ENDPOINT" \
             --credentials-file "$CREDENTIALS_FILE" \
             cp "s3://$S3_BUCKET/$S3_BUCKET_PATH/*" "$new/"; then
        rm -rf "$configs" && mv "$new" "$configs"
    else
        echo "Peer download failed, keeping the last copy" >&2
    fi
}

# Allow tests to source the functions without running the reloader.
[[ "${BASH_SOURCE[0]}" != "$0" ]] && return 0

KUBE_PUBLIC_CLUSTER_INFO=$(kubectl get cm -n kube-public cluster-info -o yaml)
KUBERNETES_SERVER_URL="$(echo "$KUBE_PUBLIC_CLUSTER_INFO" | yq '.data.kubeconfig | from_yaml | .clusters[0].cluster.server')"
KUBERNETES_CLUSTER_CA=$(echo "$KUBE_PUBLIC_CLUSTER_INFO" | yq '.data.kubeconfig | from_yaml | .clusters[0].cluster.certificate-authority-data')

SERVICE_ACCOUNT_DIR="/var/run/secrets/kubernetes.io/serviceaccount"
KUBERNETES_NAMESPACE=$(cat "$SERVICE_ACCOUNT_DIR"/namespace)
KUBERNETES_USER_TOKEN=$(cat "$SERVICE_ACCOUNT_DIR"/token)
# Kept out of configs/, which the download below overwrites.
LOCAL_KUBECONFIG="$HOME/.kube/local/$LOCAL_CLUSTER_NAME"
mkdir -p "$HOME"/.kube/configs "$HOME"/.kube/local

cat > "$LOCAL_KUBECONFIG" <<EOF
apiVersion: v1
kind: Config
preferences: {}
current-context: null
clusters:
- name: $LOCAL_CLUSTER_NAME
  cluster:
    server: $KUBERNETES_SERVER_URL
    certificate-authority-data: $KUBERNETES_CLUSTER_CA
users:
- name: $LOCAL_CLUSTER_NAME-keessServiceAccount
  user:
    token: $KUBERNETES_USER_TOKEN
contexts:
- context:
    cluster: $LOCAL_CLUSTER_NAME
    user: $LOCAL_CLUSTER_NAME-keessServiceAccount
    namespace: $KUBERNETES_NAMESPACE
  name: $LOCAL_CLUSTER_NAME
EOF

set -x

# Sanitize $S3_BUCKET_PATH to remove leading and trailing slashes
S3_BUCKET_PATH=$(echo "$S3_BUCKET_PATH" | sed 's|^/||;s|/$||')

s5cmd --endpoint-url "$S3_ENDPOINT" \
      --credentials-file "$CREDENTIALS_FILE" \
      cp "$LOCAL_KUBECONFIG" "s3://$S3_BUCKET/$S3_BUCKET_PATH/$LOCAL_CLUSTER_NAME"

while true; do
    download_peers "$HOME/.kube/configs"

    KUBECONFIG=$(kubeconfig_paths "$LOCAL_KUBECONFIG" "$HOME/.kube/configs" "$HOME/.kube/peers")
    export KUBECONFIG
    kubectl config view --flatten > /root/.kube/config
    unset KUBECONFIG
    sleep 60
done
