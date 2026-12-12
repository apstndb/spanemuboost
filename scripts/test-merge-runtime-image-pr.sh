#!/usr/bin/env bash
# Check the merge gate with a fake GitHub CLI. No live API requests.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
fixture=$(mktemp -d "${TMPDIR:-/tmp}/image-merge-test.XXXXXX")
trap 'rm -rf -- "$fixture"' EXIT
export MERGE_FIXTURE=$fixture PATH="$fixture:$PATH"
export GITHUB_REPOSITORY=apstndb/spanemuboost GITHUB_REPOSITORY_ID=902526165
export GH_TOKEN=fixture-status RESERVATION_TOKEN=fixture-app
export GITHUB_EVENT_NAME=workflow_run GITHUB_SERVER_URL=https://github.com GITHUB_RUN_ID=42
export HEAD_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
export BASE_SHA=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
export MANAGED_BRANCH=automation/runtime-images-octo-sts
export EVENT_OWNER=apstndb EVENT_HEAD=$HEAD_SHA EVENT_REPO_ID=$GITHUB_REPOSITORY_ID EVENT_BRANCH=$MANAGED_BRANCH
export SCENARIO=pass
cat >"$fixture/gh" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == api ]]
case "$2" in
  repos/apstndb/spanemuboost/pulls)
    if [[ "$GITHUB_EVENT_NAME" != workflow_run ]]; then
      if [[ "$SCENARIO" == no-pr ]]; then echo '[[]]'; else echo '[[{"number":123}]]'; fi
      exit 0
    fi
    owner=apstndb
    if [[ "$SCENARIO" == ordinary-fork ]]; then owner=forker; fi
    [[ "$*" == *"--method GET"* && "$*" == *"head=$owner:$EVENT_BRANCH"* ]]
    pr=$(gh api repos/apstndb/spanemuboost/pulls/123)
    jq -n --argjson pr "$pr" --arg scenario "$SCENARIO" '
      if $scenario=="no-pr" then [[]]
      elif $scenario=="ambiguous" then [[$pr,($pr|.number=124)]]
      elif $scenario=="stale-event" then [[$pr | .head.sha="old"]]
      else [[$pr]] end' ;;
  repos/apstndb/spanemuboost/pulls/123)
    jq -n --arg head "$HEAD_SHA" --arg base "$BASE_SHA" --arg branch "$MANAGED_BRANCH" \
      --arg scenario "$SCENARIO" '
      def repo: {id:902526165};
      {number:123,node_id:"fixture-node",state:"open",draft:($scenario=="draft"),mergeable:true,changed_files:2,
        user:{type:"Bot",id:(if $scenario=="other-bot" then 123 else 362053602 end)},
        body:"<!-- spanemuboost-runtime-image-pr:v1 -->",
        head:{sha:$head,ref:$branch,repo:repo},base:{sha:$base,ref:"main",repo:repo}}
      | if $scenario=="fork" then .head.repo.id=1
        elif $scenario=="ordinary-fork" then .head.repo.id=2 | .head.ref="topic"
        elif ($scenario=="ordinary" or $scenario=="copied-tip")
          then .head.ref="topic" | .user={id:123,type:"User"}
        elif $scenario=="ordinary-app" then .head.ref="other-app-task"
        elif $scenario=="armed" then .auto_merge={merge_method:"squash"}
        else . end
    ' ;;
  repos/apstndb/spanemuboost/git/commits/*)
    digest=$(printf 'sha256:%064d' 2)
    emulator=$digest
    if [[ "$SCENARIO" == restored ]]; then emulator=$(printf 'sha256:%064d' 3); fi
    jq -n --arg head "$HEAD_SHA" --arg scenario "$SCENARIO" --arg digest "$digest" --arg emulator "$emulator" '
      ("\n\nRuntime-Image-Digests: " + ({DefaultEmulatorImage:$emulator,LatestLTSOmniImage:$digest}|tojson)) as $snapshot
      | {sha:$head,message:(if $scenario=="ordinary" or $scenario=="ordinary-fork" or $scenario=="ordinary-app" or $scenario=="unmarked" then "Topic"
       else "[spanemuboost-runtime-images:v1] Fixture" +
         (if $scenario=="legacy" then "" elif $scenario=="duplicate" then $snapshot+$snapshot else $snapshot end)
       end)}
    ' ;;
  repos/apstndb/spanemuboost/contents/*)
    case "$2" in
      *"ref=$BASE_SHA") tag=old ;;
      *"ref=$HEAD_SHA") tag=new ;;
      *) exit 7 ;;
    esac
    jq -n --arg tag "$tag" --arg scenario "$SCENARIO" '
      {DefaultEmulatorImage:("registry.test/emulator:"+$tag),DefaultOmniImage:"registry.test/omni:stable",
       LatestLTSOmniImage:("registry.test/omni:"+$tag)}
      | if $scenario=="changed-repo" and $tag=="new" then .DefaultEmulatorImage="other.test/emulator:new" else . end' ;;
  repos/apstndb/spanemuboost/branches/main)
    if [[ "$SCENARIO" == no-required-gate ]]; then
      echo '{"protected":true,"protection":{"required_status_checks":{"contexts":[]}}}'
    else
      echo '{"protected":true,"protection":{"required_status_checks":{"contexts":["lint","omni-smoke","runtime-image-merge-policy","podman-smoke","build-and-test"]}}}'
    fi ;;
  repos/apstndb/spanemuboost/compare/*)
    [[ "$2" == "repos/apstndb/spanemuboost/compare/$BASE_SHA...$HEAD_SHA" ]]
    jq -n --arg base "$BASE_SHA" --arg scenario "$SCENARIO" '
      {status:"ahead",merge_base_commit:{sha:$base},
        files:[{filename:"images_generated.go",status:"modified"},{filename:"runtime-images.json",status:"modified"}]}
      | if $scenario=="rename" then .files[0].status="renamed"
        elif $scenario=="extra-path" then .files[0].filename="README.md"
        elif $scenario=="stale-base" then .merge_base_commit.sha="old"
        else . end
    ' ;;
  repos/apstndb/spanemuboost/actions/workflows/*/runs)
    workflow=${2##*/workflows/}; workflow=${workflow%/runs}
    jq -n --arg head "$HEAD_SHA" --arg branch "$MANAGED_BRANCH" --arg scenario "$SCENARIO" --arg workflow "$workflow" '
      {id:(if $workflow=="go.yml" then 1 else 2 end),run_attempt:2,
        event:"pull_request",head_sha:$head,head_branch:$branch,head_repository:{id:902526165},
        pull_requests:[{number:123,base:{ref:"main"}}], actor:{id:362053602},status:"completed",conclusion:"success"}
      | if $scenario=="stale-ci" then .head_sha="old"
        elif $scenario=="manual-ci" then .event="workflow_dispatch"
        elif $scenario=="human-ci" then .actor.id=42
        elif $scenario=="ci-without-pr-list" then .pull_requests=[]
        elif $scenario=="ci-other-pr" then .pull_requests[0].number=124
        elif $scenario=="newer-pending" then [.,(.|.id=3|.status="in_progress"|.conclusion=null)]
        else [.] end
      | if type=="object" then [.] else . end
      | [{workflow_runs:.}]
    ' ;;
  repos/apstndb/spanemuboost/actions/runs/*/jobs)
    case "$2" in
      */runs/1/*) names='["build-and-test","omni-smoke","podman-smoke"]' ;;
      */runs/2/*) names='["lint"]' ;;
      *) exit 7 ;;
    esac
    jq -n --argjson names "$names" --arg head "$HEAD_SHA" --arg scenario "$SCENARIO" '
      [{jobs:[$names[] | {name:.,status:"completed",conclusion:"success",head_sha:$head,run_attempt:2}]}]
      | if $scenario=="failed-job" then .[0].jobs[0].conclusion="failure"
        elif $scenario=="missing-job" then del(.[0].jobs[0])
        elif $scenario=="wrong-attempt" then .[0].jobs[].run_attempt=1
        elif $scenario=="partial-rerun" and ($names|length)>1
          then .[0].jobs[0].run_attempt=1 | .[0].jobs += [
            (.[0].jobs[1] | .run_attempt=1 | .conclusion="failure")]
        elif $scenario=="later-job-failed"
          then .[0].jobs += [(.[0].jobs[0] | .run_attempt=3 | .conclusion="failure")]
        elif $scenario=="wrong-job-head" then .[0].jobs[0].head_sha="old"
        else . end
    ' ;;
  installation/repositories)
    [[ "$GH_TOKEN" == fixture-app ]]
    if [[ "$SCENARIO" == broad-token ]]; then
      echo '[{"repositories":[{"id":902526165},{"id":5}]}]'
    else
      echo '[{"repositories":[{"id":902526165}]}]'
    fi ;;
  graphql)
    if [[ "$*" == *autoMergeAllowed* ]]; then
      [[ "$GH_TOKEN" == fixture-status && "$*" == *owner=apstndb* && "$*" == *name=spanemuboost* ]]
      jq -n --arg scenario "$SCENARIO" '
        {data:{repository:{autoMergeAllowed:($scenario!="native-disabled"),
          squashMergeAllowed:true,mergeCommitAllowed:false,rebaseMergeAllowed:false}}}
      '
      exit 0
    fi
    [[ "$GH_TOKEN" == fixture-app ]]
    [[ "$*" == *enablePullRequestAutoMerge* && "$*" == *mergeMethod:SQUASH*
       && "$*" == *"head=$HEAD_SHA"* && "$*" == *id=fixture-node* ]]
    printf 'reserve\n' >>"$MERGE_FIXTURE/writes"
    if [[ "$SCENARIO" == reservation-rejected ]]; then exit 7; fi
    jq -n --arg head "$HEAD_SHA" '
      {data:{enablePullRequestAutoMerge:{pullRequest:{headRefOid:$head,autoMergeRequest:{mergeMethod:"SQUASH"}}}}}
    ' ;;
  repos/apstndb/spanemuboost/statuses/*)
    [[ "$GH_TOKEN" == fixture-status && "$2" == "repos/apstndb/spanemuboost/statuses/$HEAD_SHA" ]]
    [[ "$*" == *context=runtime-image-merge-policy* ]]
    if [[ "$*" == *state=failure* ]]; then
      printf 'held\n' >>"$MERGE_FIXTURE/writes"
      exit 0
    fi
    [[ "$*" == *state=success* ]]
    if [[ "$SCENARIO" != ordinary && "$SCENARIO" != ordinary-fork && "$SCENARIO" != ordinary-app && "$SCENARIO" != armed ]]; then
      [[ $(cat "$MERGE_FIXTURE/writes") == reserve ]]
    fi
    printf 'status\n' >>"$MERGE_FIXTURE/writes" ;;
  *) exit 7 ;;
esac
STUB
cat >"$fixture/crane" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  digest)
    case "$2" in
      registry.test/*:old) printf 'sha256:%064d\n' 1 ;;
      registry.test/emulator:new)
        if [[ "$SCENARIO" == moved || "$SCENARIO" == restored ]]; then printf 'sha256:%064d\n' 3; else printf 'sha256:%064d\n' 2; fi ;;
      registry.test/*:new) printf 'sha256:%064d\n' 2 ;;
      *) exit 7 ;;
    esac ;;
  manifest)
    [[ "$2" == registry.test/*@sha256:* ]]
    platforms='[{"os":"linux","architecture":"arm64"},{"os":"linux","architecture":"amd64"}]'
    if [[ "$SCENARIO" == emulator-loss && "$2" == registry.test/emulator@*2 ]]; then
      platforms='[{"os":"linux","architecture":"amd64"}]'
    elif [[ "$2" == registry.test/omni@*2 ]]; then
      case "$SCENARIO" in
        platform-loss|config-failure|single-pass)
          echo '{"mediaType":"application/vnd.docker.distribution.manifest.v2+json"}'
          exit 0 ;;
        registry-failure) exit 7 ;;
        unknown-platform) platforms='[{"os":"linux"}]' ;;
        empty-index) platforms='[]' ;;
        *) platforms='[{"os":"linux","architecture":"amd64"},{"os":"linux","architecture":"arm64"},{"os":"linux","architecture":"arm","variant":"v7"}]' ;;
      esac
    elif [[ "$SCENARIO" == single-pass && "$2" == registry.test/omni@*1 ]]; then
      echo '{"mediaType":"application/vnd.oci.image.manifest.v1+json"}'
      exit 0
    fi
    jq -n --argjson platforms "$platforms" '
      {mediaType:"application/vnd.oci.image.index.v1+json", manifests:([$platforms[] | {platform:.}]
       + [{annotations:{"vnd.docker.reference.type":"attestation-manifest"},platform:{os:"unknown",architecture:"unknown"}}])}' ;;
  config)
    [[ "$2" == registry.test/omni@sha256:* && "$SCENARIO" != config-failure ]]
    echo '{"os":"linux","architecture":"amd64"}' ;;
  *) exit 7 ;;
esac
STUB
chmod +x "$fixture/gh" "$fixture/crane"

plan=$(bash "$root/scripts/merge-runtime-image-pr.sh")
jq -e --arg head "$HEAD_SHA" --arg base "$BASE_SHA" \
  '. == {number:123,node:"fixture-node",head:$head,base:$base}' <<<"$plan" >/dev/null
test ! -e "$fixture/writes"
for scenario in no-pr ambiguous stale-event draft other-bot fork unmarked rename extra-path stale-base stale-ci manual-ci \
  human-ci ci-other-pr newer-pending failed-job missing-job wrong-attempt wrong-job-head later-job-failed; do
  result=$(SCENARIO=$scenario bash "$root/scripts/merge-runtime-image-pr.sh" "$plan")
  [[ -z "$result" && ! -e "$fixture/writes" ]]
done
# Even a compatible registry result cannot reuse CI after a tag move.
# Check the initial plan, a manual dispatch and a move before reservation.
for scenario in moved legacy duplicate; do
  result=$(SCENARIO=$scenario bash "$root/scripts/merge-runtime-image-pr.sh")
  [[ -z "$result" && $(cat "$fixture/writes") == held ]]
  rm -- "$fixture/writes"
done
GITHUB_EVENT_NAME=workflow_dispatch EVENT_PR=123 SCENARIO=moved bash "$root/scripts/merge-runtime-image-pr.sh"
[[ $(cat "$fixture/writes") == held ]]
rm -- "$fixture/writes"
for scenario in moved emulator-loss platform-loss config-failure unknown-platform empty-index registry-failure changed-repo; do
  result=$(SCENARIO=$scenario bash "$root/scripts/merge-runtime-image-pr.sh" "$plan")
  [[ -z "$result" && $(cat "$fixture/writes") == held ]]
  rm -- "$fixture/writes"
done
# The same tag now resolves to digest 3 with ARM64 restored. Only a fresh
# plan for the new head can reserve the merge after the new checks pass.
(
  export SCENARIO=restored HEAD_SHA=cccccccccccccccccccccccccccccccccccccccc
  export EVENT_HEAD=$HEAD_SHA
  bash "$root/scripts/merge-runtime-image-pr.sh" "$plan"
  test ! -e "$fixture/writes"
  fresh=$(bash "$root/scripts/merge-runtime-image-pr.sh")
  [[ $(jq -r .head <<<"$fresh") == "$HEAD_SHA" ]]
  bash "$root/scripts/merge-runtime-image-pr.sh" "$fresh"
  [[ $(cat "$fixture/writes") == $'reserve\nstatus' ]]
  rm -- "$fixture/writes"
)
[[ "$(SCENARIO=single-pass bash "$root/scripts/merge-runtime-image-pr.sh")" == "$plan" ]]
stale_plan=$(jq -c '.head="old"' <<<"$plan")
[[ -z "$(bash "$root/scripts/merge-runtime-image-pr.sh" "$stale_plan")" ]]
[[ -z "$(EVENT_HEAD=old bash "$root/scripts/merge-runtime-image-pr.sh" "$plan")" ]]
for scenario in broad-token no-required-gate native-disabled; do
  if SCENARIO=$scenario bash "$root/scripts/merge-runtime-image-pr.sh" "$plan"; then
    echo "Accepted ineligible scenario $scenario" >&2
    exit 1
  fi
  test ! -e "$fixture/writes"
done
if SCENARIO=reservation-rejected bash "$root/scripts/merge-runtime-image-pr.sh" "$plan"; then
  echo 'Published the required status after a failed reservation' >&2
  exit 1
fi
[[ $(cat "$fixture/writes") == reserve ]]
rm -- "$fixture/writes"
[[ "$(SCENARIO=partial-rerun bash "$root/scripts/merge-runtime-image-pr.sh")" == "$plan" ]]
[[ "$(SCENARIO=ci-without-pr-list bash "$root/scripts/merge-runtime-image-pr.sh")" == "$plan" ]]
SCENARIO=pass bash "$root/scripts/merge-runtime-image-pr.sh" "$plan"
[[ $(cat "$fixture/writes") == $'reserve\nstatus' ]]
rm -- "$fixture/writes"
SCENARIO=armed bash "$root/scripts/merge-runtime-image-pr.sh" "$plan"
[[ $(cat "$fixture/writes") == status ]]
rm -- "$fixture/writes"
EVENT_BRANCH=topic SCENARIO=copied-tip bash "$root/scripts/merge-runtime-image-pr.sh"
EVENT_BRANCH=wrong SCENARIO=ordinary bash "$root/scripts/merge-runtime-image-pr.sh"
EVENT_OWNER=forker EVENT_BRANCH=topic SCENARIO=ordinary-fork bash "$root/scripts/merge-runtime-image-pr.sh"
EVENT_OWNER='' bash "$root/scripts/merge-runtime-image-pr.sh"
EVENT_REPO_ID='' bash "$root/scripts/merge-runtime-image-pr.sh"
test ! -e "$fixture/writes"
for scenario in ordinary ordinary-app ordinary-fork; do
  branch=topic
  owner=apstndb
  repo_id=$GITHUB_REPOSITORY_ID
  if [[ "$scenario" == ordinary-app ]]; then branch=other-app-task; fi
  if [[ "$scenario" == ordinary-fork ]]; then repo_id=2; owner=forker; fi
  result=$(EVENT_OWNER=$owner EVENT_BRANCH=$branch EVENT_REPO_ID=$repo_id SCENARIO=$scenario \
    bash "$root/scripts/merge-runtime-image-pr.sh")
  [[ -z "$result" && $(cat "$fixture/writes") == status ]]
  rm -- "$fixture/writes"
done
GITHUB_EVENT_NAME=workflow_dispatch EVENT_PR=123 SCENARIO=ordinary \
  bash "$root/scripts/merge-runtime-image-pr.sh"
[[ $(cat "$fixture/writes") == status ]]
printf 'Offline native auto-merge gate scenarios passed\n'
