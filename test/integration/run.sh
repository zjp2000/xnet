#!/usr/bin/env bash
set -euo pipefail

repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd -P)

main() {
    local suite=${SUITE-all} name
    local -a suites launch=()
    (( $# == 0 )) || { printf '请通过 SUITE 等环境变量设置选项\n' >&2; return 2; }
    case $suite in
        all) suites=(agent datapath hooks policy) ;;
        agent|datapath|hooks|policy) suites=("$suite") ;;
        *) printf '未知 Integration 套件：%s\n' "$suite" >&2; return 2 ;;
    esac

    if (( EUID != 0 )); then
        command -v sudo >/dev/null || { printf '需要 root 或 sudo\n' >&2; return 1; }
        # Defaults and per-suite dependencies belong to the test libraries.
        launch=(sudo -- env)
        if [[ -v CNI_PATH ]]; then launch+=("CNI_PATH=$CNI_PATH"); fi
        if [[ -v XNET_BIN_DIR ]]; then launch+=("XNET_BIN_DIR=$XNET_BIN_DIR"); fi
    fi
    for name in "${suites[@]}"; do
        printf '\n[Integration] Running %s tests\n' "$name"
        "${launch[@]}" "$repo/test/integration/$name.sh"
    done
}

main "$@"
