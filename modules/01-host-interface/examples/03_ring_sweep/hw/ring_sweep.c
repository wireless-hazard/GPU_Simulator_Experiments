/*
 * ring_sweep.c: example 03 on a real AMD GPU.
 *
 * Launches N empty kernels back to back on queues of different sizes and
 * measures the wall-clock time per launch. The producer-side wait in
 * lab_publish (write_index - read_index >= size) is the real counterpart of
 * MGPUSim's driver.blocked(): with a small ring the host stalls until the CP
 * consumes packets.
 *
 * What the simulator lets you change but a real GPU does not:
 *   - the CP's packet read-ahead (prefetch) is fixed by hardware/firmware;
 *   - the ring location is chosen by ROCr: host memory (GTT) by default,
 *     device memory with HSA_ALLOCATE_QUEUE_DEV_MEM=1 (needs large-BAR PCIe).
 *     Compare:  ./ring_sweep   vs   HSA_ALLOCATE_QUEUE_DEV_MEM=1 ./ring_sweep
 * HSA also requires power-of-two sizes of at least HSA_AGENT_INFO_QUEUE_MIN_SIZE.
 *
 *   ./ring_sweep               64 launches, sizes from the minimum up to 4096
 *   ./ring_sweep -n 1000
 *
 * Needs an AMD GPU (/dev/kfd). Elsewhere it exits with status 2.
 */
#include "../../../hw/common/hsa_lab.h"
#include "../../../hw/common/packet_print.h"

#include <inttypes.h>

/* Launch n kernels; wait after each one (each=1) or only for the last. */
static double run(lab_gpu_t *gpu, lab_kernel_t *k, uint32_t size, long n, int each) {
    hsa_queue_t *q = lab_queue_create(gpu, size);
    hsa_signal_t done, none = {0};
    HSA_CHECK(hsa_signal_create(1, 0, NULL, &done));
    void *kernarg = lab_kernarg_alloc(gpu, k->kernarg_size);
    uint16_t header = aql_header(1, HSA_FENCE_SCOPE_AGENT, HSA_FENCE_SCOPE_AGENT);
    uint16_t setup = 1 << HSA_KERNEL_DISPATCH_PACKET_SETUP_DIMENSIONS;

    uint64_t t0 = lab_now_ns(gpu);
    for (long i = 0; i < n; i++) {
        int last = i == n - 1;
        hsa_kernel_dispatch_packet_t body;
        /* Only packets we wait for carry a completion signal; the barrier bit
           keeps them in order, so the last one completing means all did. */
        lab_dispatch_body(&body, k, 64, 64, kernarg, (each || last) ? done : none);
        lab_publish(q, &body, header, setup, NULL);
        if (each || last) {
            lab_wait(done);
            hsa_signal_store_screlease(done, 1);
        }
    }
    uint64_t t1 = lab_now_ns(gpu);

    HSA_CHECK(hsa_signal_destroy(done));
    HSA_CHECK(hsa_queue_destroy(q));
    return (double)(t1 - t0);
}

int main(int argc, char **argv) {
    long n = lab_opt_int(argc, argv, "n", 64);
    long max = lab_opt_int(argc, argv, "max-size", 4096);
    const char *hsaco = lab_opt(argc, argv, "hsaco", LAB_DEFAULT_HSACO);
    const char *devmem = getenv("HSA_ALLOCATE_QUEUE_DEV_MEM");

    lab_gpu_t gpu;
    lab_init(&gpu);
    lab_kernel_t k;
    lab_load_kernel(&gpu, hsaco, "empty_kernel", &k);
    run(&gpu, &k, gpu.queue_min_size, 8, 1); /* warm up: first launch pays one-time costs */

    printf("GPU %s, %ld empty kernels, ring in %s memory\n\n", gpu.name, n,
           devmem && strcmp(devmem, "1") == 0 ? "device" : "host (GTT)");
    printf("ring_size  sync  total_us  ns/launch\n");
    for (uint64_t size = gpu.queue_min_size; size <= (uint64_t)max && size <= gpu.queue_max_size; size *= 4) {
        for (int each = 1; each >= 0; each--) {
            double ns = run(&gpu, &k, (uint32_t)size, n, each);
            printf("%9" PRIu64 "  %-4s  %8.2f  %9.1f\n", size, each ? "each" : "end", ns / 1000, ns / (double)n);
        }
    }

    HSA_CHECK(hsa_executable_destroy(k.executable));
    HSA_CHECK(hsa_code_object_reader_destroy(k.reader));
    HSA_CHECK(hsa_shut_down());
    return 0;
}
