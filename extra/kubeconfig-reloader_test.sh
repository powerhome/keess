#!/usr/bin/env bash
# Checks the peer validation in kubeconfig-reloader.sh. Needs bash and yq (mikefarah v4).
set -euo pipefail
# shellcheck source=extra/kubeconfig-reloader.sh
source "$(dirname "$0")/kubeconfig-reloader.sh"

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
fail=0

# write NAME USER_YAML [CLUSTER_YAML] [CONTEXT_NAME]
write() {
    local name=$1 user=$2 cluster=${3:-"{server: https://1.2.3.4:6443, certificate-authority-data: Q0E=}"} ctx=${4:-$1}
    cat > "$dir/$name" <<YAML
apiVersion: v1
kind: Config
clusters: [{name: $ctx, cluster: $cluster}]
users: [{name: $ctx-keessServiceAccount, user: $user}]
contexts: [{name: $ctx, context: {cluster: $ctx, user: $ctx-keessServiceAccount, namespace: keess}}]
YAML
}

expect() {
    local want=$1 name=$2 got=valid
    valid_kubeconfig "$dir/$name" || got=invalid
    if [[ $got != "$want" ]]; then echo "FAIL $name: want $want, got $got"; fail=1; else echo "ok   $name: $got"; fi
}

write wc-good "{token: abc}";                                            expect valid wc-good
write wc-exec "{exec: {apiVersion: v1, command: /bin/sh}}";             expect invalid wc-exec
write wc-token-exec "{token: abc, exec: {command: /bin/sh}}";           expect invalid wc-token-exec
write wc-token-file "{tokenFile: /var/run/secrets/token}";              expect invalid wc-token-file
write wc-auth-provider "{auth-provider: {name: oidc}}";                 expect invalid wc-auth-provider
write wc-insecure "{token: abc}" "{server: https://1.2.3.4, insecure-skip-tls-verify: true}"; expect invalid wc-insecure
write wc-ca-path "{token: abc}" "{server: https://1.2.3.4, certificate-authority: /ca.crt}";  expect invalid wc-ca-path
write wc-http "{token: abc}" "{server: http://1.2.3.4, certificate-authority-data: Q0E=}";     expect invalid wc-http
write aaa-shadow "{token: abc}" "" wc-prod-hq;                           expect invalid aaa-shadow
write Bad_Name "{token: abc}";                                           expect invalid Bad_Name
cat > "$dir/wc-two" <<YAML
clusters: [{name: wc-two, cluster: {server: https://1.2.3.4, certificate-authority-data: Q0E=}}]
users: [{name: wc-two-keessServiceAccount, user: {token: abc}}]
contexts:
- {name: wc-two, context: {cluster: wc-two, user: wc-two-keessServiceAccount}}
- {name: wc-prod-hq, context: {cluster: wc-two, user: wc-two-keessServiceAccount}}
YAML
expect invalid wc-two

# Same layout the reloader itself uploads.
cat > "$dir/wc-generated" <<YAML
apiVersion: v1
kind: Config
preferences: {}
current-context: null
clusters:
- name: wc-generated
  cluster:
    server: https://10.0.0.1:6443
    certificate-authority-data: Q0E=
users:
- name: wc-generated-keessServiceAccount
  user:
    token: eyJhbGciOi
contexts:
- context:
    cluster: wc-generated
    user: wc-generated-keessServiceAccount
    namespace: keess
  name: wc-generated
YAML
expect valid wc-generated

# yq and kubectl must not disagree on what a file says.
{ write wc-multi "{exec: {command: /bin/sh}}"; cat "$dir/wc-multi"; echo ---; write wc-multi "{token: abc}"; cat "$dir/wc-multi"; } > "$dir/tmp"
mv "$dir/tmp" "$dir/wc-multi";                                           expect invalid wc-multi
write wc-merge "{<<: *a}"
sed -i.bak '1i\
x: \&a {token: abc, exec: {command: /bin/sh}}
' "$dir/wc-merge" && rm "$dir/wc-merge.bak";                             expect invalid wc-merge

# Merge list: the local file as is, valid top-level peers rebuilt, everything else left out.
configs=$dir/configs out=$dir/out
mkdir -p "$configs/nested" "$dir/local"
echo local > "$dir/local/wc-local"
cp "$dir/wc-good" "$dir/wc-generated" "$dir/wc-exec" "$configs/"
cp "$dir/wc-exec" "$configs/wc-local" # a downloaded copy of the local file is never merged
cp "$dir/wc-exec" "$configs/nested/wc-local"
cp "$dir/wc-good" "$configs/nested/wc-good"
cp "$dir/wc-exec" "$configs/x wc-local"
want="$dir/local/wc-local:$out/wc-generated:$out/wc-good"
got=$(kubeconfig_paths "$dir/local/wc-local" "$configs" "$out" 2>/dev/null)
if [[ $got == "$want" ]]; then echo "ok   merge list"; else echo "FAIL merge list: $got"; fail=1; fi
if [[ $(yq '.users[0].user.token' "$out/wc-generated") == eyJhbGciOi ]]; then echo "ok   rebuilt token"; else echo "FAIL rebuilt token"; fail=1; fi

exit $fail
