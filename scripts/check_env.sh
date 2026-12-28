#!/usr/bin/env bash
# Verifies that the toolchain needed by MGPUSIM and the kernel builds is in place.
# Usage: source env.sh && scripts/check_env.sh
set -uo pipefail

fail=0
pass() { printf '  [ OK ] %s\n' "$1"; }
bad()  { printf '  [FAIL] %s\n' "$1"; fail=1; }

echo "Go"
if ! command -v go >/dev/null; then
    bad "go not found on PATH (did you 'source env.sh'?)"
else
    gv=$(go version)
    goos_arch=$(go env GOOS)/$(go env GOARCH)
    minor=$(go env GOVERSION | sed -E 's/^go1\.([0-9]+).*/\1/')
    [[ "$goos_arch" == linux/amd64 ]] && pass "$gv" ||
        bad "$gv  -> need a linux/amd64 build (32-bit Go cannot run MGPUSIM)"
    (( minor >= 27 )) && pass "Go >= 1.27" || bad "Go 1.$minor is older than the 1.27 MGPUSIM requires"
fi

echo "ROCm"
rocm=${ROCM_PATH:-}
if [[ -z "$rocm" ]]; then
    bad "ROCM_PATH is not set (did you 'source env.sh'?)"
else
    ver=$(cat "$rocm/.info/version" 2>/dev/null || echo missing)
    [[ "$ver" == 10.2.0 ]] && pass "ROCM_PATH=$rocm (version $ver)" ||
        bad "ROCM_PATH=$rocm has version '$ver', MGPUSIM's gfx942 builds need 10.2.0"
    clang="$rocm/lib/llvm/bin/clang++"
    if [[ -x "$clang" ]]; then
        pass "$("$clang" --version | head -1)"
        if echo '__global__ void k(){}' |
            "$clang" --rocm-path="$rocm" --offload-arch=gfx942 --offload-device-only \
                -x hip -c - -o /dev/null 2>/dev/null; then
            pass "AMD clang compiles HIP for gfx942"
        else
            bad "AMD clang could not compile a trivial HIP kernel for gfx942"
            # Most common cause: clang picks the newest /usr/lib/gcc/<triple>/N
            # but libstdc++-N-dev (the C++ headers) is not installed for it.
            gcc_dir=$("$clang" -v 2>&1 </dev/null | sed -n 's/^Selected GCC installation: //p')
            gcc_major=${gcc_dir##*/}
            if [[ "$gcc_major" =~ ^[0-9]+$ && ! -d /usr/include/c++/$gcc_major ]]; then
                echo "         clang selected GCC $gcc_major ($gcc_dir) but /usr/include/c++/$gcc_major is missing."
                echo "         Fix: sudo apt-get install libstdc++-$gcc_major-dev"
            fi
        fi
    else
        bad "$clang not found"
    fi
    [[ -x "$rocm/lib/llvm/bin/clang-offload-bundler" ]] && pass "clang-offload-bundler present" ||
        bad "clang-offload-bundler missing"
fi

echo "Other tools"
for t in git make g++ sqlite3; do
    command -v "$t" >/dev/null && pass "$t" || bad "$t not found"
done
[[ -f "${MGPUSIM_ROOT:-mgpusim}/go.mod" ]] && pass "mgpusim submodule checked out" ||
    bad "mgpusim submodule missing: run 'git submodule update --init'"

echo
if (( fail )); then echo "Some checks failed."; exit 1; fi
echo "All checks passed."
