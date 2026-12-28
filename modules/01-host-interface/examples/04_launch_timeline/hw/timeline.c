/*
 * timeline.c: example 04 on a real AMD GPU.
 *
 * Prints the same journey as ../sim/timeline.sql, measured on hardware:
 *
 *   host:  reserve write index -> header stored (packet valid) -> doorbell rung
 *   GPU:   dispatch start -> dispatch end   (from the CP, via ROCr profiling)
 *   host:  completion signal observed
 *
 * All times use the HSA system timestamp clock, which ROCr keeps in step with
 * the GPU clock, so host and GPU events share one time axis. The interval
 * "doorbell -> GPU start" is the real counterpart of the simulator's
 * doorbell -> CP -> packet fetch -> dispatch path.
 *
 * On real hardware the tool for the whole picture is rocprofv3, the analog of
 * MGPUSim's -trace-vis:   rocprofv3 --kernel-trace --hsa-trace -- ./timeline
 *
 *   ./timeline           3 launches
 *   ./timeline -n 10
 *
 * Needs an AMD GPU (/dev/kfd). Elsewhere it exits with status 2.
 */
#include "../../../hw/common/hsa_lab.h"
#include "../../../hw/common/packet_print.h"

#include <inttypes.h>

int main(int argc, char **argv) {
    long n = lab_opt_int(argc, argv, "n", 3);
    long blocks = lab_opt_int(argc, argv, "blocks", 4);
    long wg = lab_opt_int(argc, argv, "wg", 256);
    const char *hsaco = lab_opt(argc, argv, "hsaco", LAB_DEFAULT_HSACO);

    lab_gpu_t gpu;
    lab_init(&gpu);
    lab_kernel_t k;
    lab_load_kernel(&gpu, hsaco, "empty_kernel", &k);
    hsa_queue_t *q = lab_queue_create(&gpu, 64);
    /* Ask the CP to record start/end timestamps for each dispatch on this queue. */
    HSA_CHECK(hsa_amd_profiling_set_profiler_enabled(q, 1));

    hsa_signal_t done;
    HSA_CHECK(hsa_signal_create(1, 0, NULL, &done));
    void *kernarg = lab_kernarg_alloc(&gpu, k.kernarg_size);
    uint16_t header = aql_header(1, HSA_FENCE_SCOPE_AGENT, HSA_FENCE_SCOPE_AGENT);
    uint16_t setup = 1 << HSA_KERNEL_DISPATCH_PACKET_SETUP_DIMENSIONS;

    printf("GPU %s, %ld empty kernels of %ld x %ld work-items, one at a time (ns)\n\n", gpu.name, n, blocks, wg);
    printf("launch  index  reserve->header  header->doorbell  doorbell->gpu_start  gpu_start->end"
           "  gpu_end->host_sees  doorbell->host_sees\n");
    for (long i = 0; i < n; i++) {
        hsa_signal_store_screlease(done, 1);
        hsa_kernel_dispatch_packet_t body;
        lab_dispatch_body(&body, &k, (uint32_t)(blocks * wg), (uint16_t)wg, kernarg, done);
        lab_launch_t l;
        lab_publish(q, &body, header, setup, &l);
        lab_wait(done);
        uint64_t seen;
        HSA_CHECK(hsa_system_get_info(HSA_SYSTEM_INFO_TIMESTAMP, &seen));

        hsa_amd_profiling_dispatch_time_t t;
        HSA_CHECK(hsa_amd_profiling_get_dispatch_time(gpu.agent, done, &t));
        printf("%6ld  %5" PRIu64 "  %15" PRIu64 "  %16" PRIu64 "  %19" PRId64 "  %14" PRIu64 "  %18" PRId64
               "  %19" PRIu64 "\n",
               i + 1, l.index, lab_ticks_to_ns(&gpu, l.t_header - l.t_reserve),
               lab_ticks_to_ns(&gpu, l.t_doorbell - l.t_header),
               (int64_t)lab_ticks_to_ns(&gpu, t.start) - (int64_t)lab_ticks_to_ns(&gpu, l.t_doorbell),
               lab_ticks_to_ns(&gpu, t.end - t.start),
               (int64_t)lab_ticks_to_ns(&gpu, seen) - (int64_t)lab_ticks_to_ns(&gpu, t.end),
               lab_ticks_to_ns(&gpu, seen - l.t_doorbell));
    }

    HSA_CHECK(hsa_signal_destroy(done));
    HSA_CHECK(hsa_queue_destroy(q));
    HSA_CHECK(hsa_executable_destroy(k.executable));
    HSA_CHECK(hsa_code_object_reader_destroy(k.reader));
    HSA_CHECK(hsa_shut_down());
    return 0;
}
