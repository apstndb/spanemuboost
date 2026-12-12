#!/usr/bin/env bash
# Compare trusted base pins with candidate data. A comparison must prove coverage.
set -euo pipefail
# The updater also needs a snapshot when coverage is still incomplete.
[[ $# == 2 || ($# == 3 && "$3" == --digests-only) ]] || exit 2
changes=$(jq -ern --argjson base "$1" --argjson head "$2" '
  # The base selects registries. Only a tag in the same repository may change.
  if ($base | keys) != ($head | keys) then error("changed pin names") else
    [$base | keys[] as $key | select(.[$key] != $head[$key])
     | (.[$key] | (capture("^(?<repo>[^@:\\s]+):[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$").repo // error("invalid base image for " + $key))) as $repo
     | if ($head[$key] | startswith($repo + ":") and
           (ltrimstr($repo + ":") | test("^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}\\z")))
       then [$key, .[$key], $head[$key]] | @tsv
       else error("invalid candidate repository or tag for " + $key) end]
     | if length==0 then error("no changed pins") else .[] end end')

resolve_digest() {
  local digest
  digest=$(crane digest "$1") || return 1
  [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
  printf '%s\n' "$digest"
}

platforms() {
  local pinned=${1%:*}@$2 manifest kind
  manifest=$(crane manifest "$pinned") || return 1
  kind=$(jq -er '.mediaType' <<<"$manifest") || return 1
  case "$kind" in
    application/vnd.oci.image.index.v1+json|application/vnd.docker.distribution.manifest.list.v2+json)
      jq -ec '[.manifests[] | select(.annotations["vnd.docker.reference.type"] != "attestation-manifest") | .platform]' <<<"$manifest" ;;
    application/vnd.oci.image.manifest.v1+json|application/vnd.docker.distribution.manifest.v2+json)
      crane config "$pinned" | jq -ec '[.]' ;;
    *) echo "Unsupported manifest type $kind for $pinned" >&2; return 1 ;;
  esac | jq -ec '
    def component: type=="string" and test("^[a-zA-Z0-9_.-]+\\z") and .!="unknown";
    if length>0 and all(.[]; (.os|component) and (.architecture|component)
        and (.variant==null or .variant=="" or (.variant|component)))
    then map([.os,.architecture,.variant] | map(select(.!=null and .!="")) | join("/")) | unique
    else error("cannot determine all runnable platforms") end'
}

# Bind the CI head to the top-level index or single manifest of each
# changed candidate. Inspect that exact object even if the tag moves again.
digests='{}'
while IFS=$'\t' read -r key old new; do
  digest=$(resolve_digest "$new")
  digests=$(jq -cS --arg key "$key" --arg digest "$digest" '.[$key]=$digest' <<<"$digests")
  if [[ ${3:-} == --digests-only ]]; then continue; fi
  old_digest=$(resolve_digest "$old")
  before=$(platforms "$old" "$old_digest")
  after=$(platforms "$new" "$digest")
  removed=$(jq -cn --argjson before "$before" --argjson after "$after" '$before - $after')
  printf '%s: %s %s -> %s %s; removed %s\n' "$key" "$old" "$before" "$new" "$after" "$removed" >&2
  [[ "$removed" == '[]' ]] || exit 1
done <<<"$changes"
printf 'Runtime-Image-Digests: %s\n' "$digests"
