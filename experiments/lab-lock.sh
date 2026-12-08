# Source from Bash before touching the shared Compose lab.
hold_lab() {
    if [[ ${CLOUDADAPT_LAB_LOCK_PID:-} == "$$" ]] && { true 9>&9; } 2>/dev/null; then
        return
    fi

    local kind=$1 root bin tmp
    shift
    root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd) || exit 1
    bin=${HOME:?HOME is required}/.cloudadapt/bin
    (umask 077 && mkdir -p -- "$bin") || exit 1
    tmp=$(mktemp "$bin/lablock.XXXXXX") || exit 1
    if ! (cd -- "$root" && go build -o "$tmp" ./cmd/lablock 9>&-) ||
        ! mv -f -- "$tmp" "$bin/lablock"; then
        rm -f -- "$tmp"
        exit 1
    fi
    CLOUDADAPT_LAB_LOCK_CHECKOUT=$root exec "$bin/lablock" exec "$kind" -- "$@"
}
