# Source from Bash before touching the shared Compose lab.
hold_lab() {
    local kind=$1 root tmp bin=${HOME:?HOME is required}/.cloudadapt/bin
    if [[ ${CLOUDADAPT_LAB_LOCK_PID:-} == "$$" ]] && "$bin/lablock" verify 2>/dev/null; then
        return
    fi

    shift
    root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd) || exit 1
    (umask 077 && mkdir -p -- "$bin") || exit 1
    tmp=$(mktemp "$bin/lablock.XXXXXX") || exit 1
    if ! (cd -- "$root" && go build -o "$tmp" ./cmd/lablock 9>&-) ||
        ! mv -f -- "$tmp" "$bin/lablock"; then
        rm -f -- "$tmp"
        exit 1
    fi
    CLOUDADAPT_LAB_LOCK_CHECKOUT=$root exec "$bin/lablock" exec "$kind" -- "$@"
}
