// The empty kernel: does nothing, so every nanosecond measured around it is
// launch path (queue, doorbell, packet fetch, dispatch, completion).
// Used by the hw/ C examples; the sim/ examples use MGPUSim's own copy in
// mgpusim/amd/benchmarks/microbench/emptykernel.
#include <hip/hip_runtime.h>

extern "C" __global__ void empty_kernel() {}
