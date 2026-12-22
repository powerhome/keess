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
    F="$name" yq -e '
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

# Allow tests to source the function without running the reloader.
[[ "${BASH_SOURCE[0]}" != "$0" ]] && return 0

KUBE_PUBLIC_CLUSTER_INFO=$(kubectl get cm -n kube-public cluster-info -o yaml)
KUBERNETES_SERVER_URL="$(echo "$KUBE_PUBLIC_CLUSTER_INFO" | yq '.data.kubeconfig | from_yaml | .clusters[0].cluster.server')"
KUBERNETES_CLUSTER_CA=$(echo "$KUBE_PUBLIC_CLUSTER_INFO" | yq '.data.kubeconfig | from_yaml | .clusters[0].cluster.certificate-authority-data')

SERVICE_ACCOUNT_DIR="/var/run/secrets/kubernetes.io/serviceaccount"
KUBERNETES_NAMESPACE=$(cat "$SERVICE_ACCOUNT_DIR"/namespace)
KUBERNETES_USER_TOKEN=$(cat "$SERVICE_ACCOUNT_DIR"/token)
mkdir -p "$HOME"/.kube/configs

cat > "$HOME/.kube/configs/$LOCAL_CLUSTER_NAME" <<EOF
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
      sync "$HOME/.kube/configs/$LOCAL_CLUSTER_NAME" "s3://$S3_BUCKET/$S3_BUCKET_PATH/$LOCAL_CLUSTER_NAME"

while true; do
    s5cmd --endpoint-url "$S3_ENDPOINT" \
          --credentials-file "$CREDENTIALS_FILE" \
          sync --delete --exclude "$LOCAL_CLUSTER_NAME" "s3://$S3_BUCKET/$S3_BUCKET_PATH/*" /root/.kube/configs

    KUBECONFIG=""
    for file in $(find "$HOME"/.kube/configs -type f | sort); do
        if [[ $(basename "$file") == "$LOCAL_CLUSTER_NAME" ]] || valid_kubeconfig "$file"; then
            KUBECONFIG="$KUBECONFIG$file:"
        else
            echo "Skipping invalid kubeconfig: $(basename "$file")" >&2
        fi
    done
    export KUBECONFIG
    kubectl config view --flatten > /root/.kube/config
    unset KUBECONFIG
    sleep 60
done
