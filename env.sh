# Source this file (do not execute it):   source env.sh
#
# Sets up the toolchain used by this repository:
#   - Go 1.27+ (64-bit) from /usr/local/go
#   - ROCm 10.2.0 (TheRock gfx94X tarball) from /opt/rocm/core-10.2
# Override ROCM_PATH before sourcing if ROCm lives elsewhere.

export REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
export MGPUSIM_ROOT="$REPO_ROOT/mgpusim"

# --- Go ---------------------------------------------------------------------
# GOTOOLCHAIN=local stops `go` from silently downloading another toolchain
# when go.mod asks for a newer version. If the installed Go is too old you get
# a clear error instead of a hidden download.
export GOTOOLCHAIN=local
case ":$PATH:" in *":/usr/local/go/bin:"*) ;; *) export PATH="/usr/local/go/bin:$PATH" ;; esac
export PATH="$PATH:$(/usr/local/go/bin/go env GOPATH 2>/dev/null || echo "$HOME/go")/bin"

# --- ROCm -------------------------------------------------------------------
# MGPUSIM's gfx942 build script requires $ROCM_PATH/.info/version == 10.2.0.
export ROCM_PATH="${ROCM_PATH:-/opt/rocm/core-10.2}"
# Append (not prepend) so ROCm's clang does not shadow the system clang.
# Use $ROCM_PATH/lib/llvm/bin/clang explicitly when you mean AMD's clang.
case ":$PATH:" in *":$ROCM_PATH/bin:"*) ;; *) export PATH="$PATH:$ROCM_PATH/bin" ;; esac
export ROCM_LLVM="$ROCM_PATH/lib/llvm/bin"
