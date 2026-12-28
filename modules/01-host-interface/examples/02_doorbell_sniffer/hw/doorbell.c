/*
 * doorbell.c: example 02 on a real AMD GPU.
 *
 * The simulator version (../sim/main.go) watches MGPUSim's runtime, driver and
 * command processor do these steps. Here the program does them itself, against
 * the user-mode queue the HSA runtime maps into this process:
 *
 *   queue    hsa_queue_create        ring buffer (base_address, size) + doorbell signal
 *   launch   reserve write index      hsa_queue_add_write_index_screlease
 *            write the 64-byte slot   base_address + (index % size) * 64
 *            store the header last    one 32-bit release store makes the packet valid
 *            ring the doorbell        hsa_signal_store_screlease(doorbell, index)
 *   done     completion signal        the CP decrements it when the kernel finishes
 *            read index               the CP advances it as it consumes packets
 *
 * No system call happens per launch: all of the above are loads and stores to
 * memory and to the MMIO doorbell page mapped at queue creation.
 *
 *   ./doorbell                      3 launches
 *   ./doorbell -n 70 -size 64       the minimum ring size (64); index 64 wraps to slot 0
 *   ./doorbell -hsaco path/to/empty.hsaco
 *
 * Needs an AMD GPU (/dev/kfd). Elsewhere it exits with status 2.
 */
#include "../../../hw/common/hsa_lab.h"
#include "../../../hw/common/packet_print.h"

#include <inttypes.h>

int main(int argc, char **argv) {
    long n = lab_opt_int(argc, argv, "n", 3);
    long size = lab_opt_int(argc, argv, "size", 64);
    long blocks = lab_opt_int(argc, argv, "blocks", 4);
    long wg = lab_opt_int(argc, argv, "wg", 256);
    const char *hsaco = lab_opt(argc, argv, "hsaco", LAB_DEFAULT_HSACO);

    lab_gpu_t gpu;
    lab_init(&gpu);
    lab_kernel_t k;
    lab_load_kernel(&gpu, hsaco, "empty_kernel", &k);
    hsa_queue_t *q = lab_queue_create(&gpu, (uint32_t)size);

    uint64_t doorbell_mmio = 0;
    hsa_amd_queue_get_info(q, HSA_AMD_QUEUE_INFO_DOORBELL_ID, &doorbell_mmio);
    printf("GPU %s, queue sizes %u..%u packets\n", gpu.name, gpu.queue_min_size, gpu.queue_max_size);
    printf("user-mode queue (HSA SysArch 1.2, Table 2-1)\n");
    printf("  type             %u\n", q->type);
    printf("  features         0x%x\n", q->features);
    printf("  base_address     %p  (ring buffer of %u x 64-byte slots)\n", q->base_address, q->size);
    printf("  doorbell_signal  0x%" PRIx64 "  (MMIO doorbell at %#" PRIx64 ")\n",
           q->doorbell_signal.handle, doorbell_mmio);
    printf("  size             %u\n", q->size);
    printf("  id               %" PRIu64 "\n", q->id);
    printf("kernel empty_kernel: kernel_object 0x%" PRIx64 ", kernarg %u B, LDS %u B, scratch %u B\n\n",
           k.kernel_object, k.kernarg_size, k.group_size, k.private_size);

    hsa_signal_t done;
    HSA_CHECK(hsa_signal_create(1, 0, NULL, &done));
    void *kernarg = lab_kernarg_alloc(&gpu, k.kernarg_size);
    uint16_t header = aql_header(1, HSA_FENCE_SCOPE_AGENT, HSA_FENCE_SCOPE_AGENT);
    uint16_t setup = 1 << HSA_KERNEL_DISPATCH_PACKET_SETUP_DIMENSIONS;

    uint8_t last[AQL_PACKET_BYTES];
    printf("launch  write_index  slot                doorbell  read_index_after  host_ns(reserve->doorbell)\n");
    for (long i = 0; i < n; i++) {
        hsa_signal_store_screlease(done, 1);
        hsa_kernel_dispatch_packet_t body;
        lab_dispatch_body(&body, &k, (uint32_t)(blocks * wg), (uint16_t)wg, kernarg, done);
        lab_launch_t l;
        lab_publish(q, &body, header, setup, &l);
        memcpy(last, l.slot, sizeof last); /* the slot as the CP will read it */
        lab_wait(done);
        printf("%6ld  %11" PRIu64 "  %p  %8" PRIu64 "  %16" PRIu64 "  %26" PRIu64 "\n", i + 1, l.index, l.slot,
               l.index, hsa_queue_load_read_index_scacquire(q),
               lab_ticks_to_ns(&gpu, l.t_doorbell - l.t_reserve));
        printf("        packet hex ");
        aql_print_hex(stdout, last);
        printf("\n");
    }

    printf("\nlast packet, copied from its ring slot right after the doorbell\n"
           "(paste any hex line above into example 01 -decode):\n");
    aql_print_packet(stdout, last);

    HSA_CHECK(hsa_signal_destroy(done));
    HSA_CHECK(hsa_queue_destroy(q));
    HSA_CHECK(hsa_executable_destroy(k.executable));
    HSA_CHECK(hsa_code_object_reader_destroy(k.reader));
    HSA_CHECK(hsa_shut_down());
    return 0;
}
