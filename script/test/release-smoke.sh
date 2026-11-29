#!/usr/bin/env bash
set -euo pipefail

makefile=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)/Makefile
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

# Isolate the fixture even when make check is called from a Git hook.
mapfile -t git_env < <(git rev-parse --local-env-vars)
unset "${git_env[@]}"
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null

git init -q -b main --bare "$tmp/origin"
git init -q -b main "$tmp/work"
cd "$tmp/work"
git remote add origin "$tmp/origin"
printf 'tagged\n' > source
git add source
git -c user.name=Test -c user.email=test@example.com commit -qm release
git -c user.name=Test -c user.email=test@example.com tag -am release v1.2.3
printf 'working tree\n' > source

mkdir "$tmp/bin"
export PATH="$tmp/bin:$PATH"
printf '%s\n' '#!/usr/bin/env bash' 'set -euo pipefail' '
case "$1" in
    build)
        [[ "$*" == "build -f script/image-builder/Dockerfile -t test.invalid/xnet:v1.2.3 -" ]]
        [[ "$(tar -xOf - source)" == tagged ]]
        ;;
    push)
        [[ "$*" == "push test.invalid/xnet:v1.2.3" ]]
        [[ ! -e fail-push ]]
        ;;
    *) exit 1 ;;
esac
printf "%s\n" "$1" >> calls' > "$tmp/bin/docker"
chmod +x "$tmp/bin/docker"

release() {
    make --no-print-directory -f "$makefile" release IMAGE_REPO=test.invalid/xnet "$@"
}

if release VERSION=v1.2.4 > output 2>&1; then exit 1; fi
grep -qF '请先创建本地标签' output
[[ ! -e calls ]]

touch fail-push
if release VERSION=v1.2.3 > output 2>&1; then exit 1; fi
[[ "$(git ls-remote --refs origin refs/tags/v1.2.3)" == "" ]]
[[ "$( < calls )" == build ]]
rm fail-push calls

release VERSION=v1.2.3
[[ "$( < calls )" == $'build\npush' ]]
[[ "$(git ls-remote --refs origin refs/tags/v1.2.3)" == "$(git rev-parse v1.2.3)"$'\trefs/tags/v1.2.3' ]]

rm calls
if release VERSION=v1.2.3 > output 2>&1; then exit 1; fi
grep -qF 'origin 已有标签' output
[[ ! -e calls ]]
