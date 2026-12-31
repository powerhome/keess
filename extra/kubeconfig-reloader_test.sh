#!/usr/bin/env bash
# Checks the peer download and validation in kubeconfig-reloader.sh. Needs bash and yq (mikefarah v4).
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

# Downloads, with a stand-in s5cmd that copies from $dir/bucket and skips files like the real sync.
export S3_ENDPOINT=x CREDENTIALS_FILE=x S3_BUCKET=x S3_BUCKET_PATH=x
bucket=$dir/bucket peers=$dir/peers s3_down=
s5cmd() {
    local cmd=$5 dest=${*: -1} file copy
    [[ $s3_down ]] && return 1
    for file in "$bucket"/*; do
        copy=$dest/$(basename "$file")
        [[ $cmd == sync && $(wc -c < "$file") == "$(wc -c < "$copy")" && ! $file -nt $copy ]] || cp -p "$file" "$copy"
    done
}
check() { if [[ $2 == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1: want $3, got $2"; fail=1; fi; }
mkdir "$bucket"
echo token-1 > "$bucket/wc-a"; echo token-1 > "$bucket/wc-b"; touch -t 202601010000.00 "$bucket"/*
download_peers "$peers"
echo token-2 > "$bucket/wc-a"; touch -t 202601010000.00 "$bucket/wc-a"
download_peers "$peers";               check "same size and time is replaced" "$(cat "$peers/wc-a")" token-2
s3_down=1; download_peers "$peers" 2>/dev/null
s3_down=;                              check "failed download keeps the last copy" "$(cd "$peers" && echo *)" "wc-a wc-b"
rm "$bucket/wc-b"
download_peers "$peers";               check "removed peer is dropped" "$(cd "$peers" && echo *)" wc-a

exit $fail
