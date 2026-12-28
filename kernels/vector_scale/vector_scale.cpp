// vector_scale: out[i] = a * in[i]
//
// A minimal HIP kernel used to exercise the full flow:
//   HIP source -> gfx942 code object (.hsaco) -> MGPUSIM (emulation / timing).
//
// Only the device code is compiled (no host main), because the "host program"
// is the Go experiment in experiments/vector_scale, which drives MGPUSIM's
// simulated runtime.
//
// extern "C" keeps the ELF symbol name unmangled ("vector_scale"), which is
// the name the Go host passes to insts.LoadKernelCodeObjectFromBytes.
#include <hip/hip_runtime.h>

extern "C" __global__ void vector_scale(float *out, const float *in, float a,
                                        unsigned int n) {
    // blockDim.x is read from the implicit (hidden) kernel arguments on
    // gfx942, so the host must fill them in. See experiments/vector_scale.
    unsigned int i = blockIdx.x * blockDim.x + threadIdx.x;
    if (i < n) {
        out[i] = a * in[i];
    }
}
