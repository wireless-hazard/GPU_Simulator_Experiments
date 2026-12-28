/* hsa_lab.c: see hsa_lab.h. */
#include "hsa_lab.h"

#include <fcntl.h>
#include <string.h>
#include <unistd.h>

/* ---- agent discovery ---------------------------------------------------- */

static hsa_status_t find_gpu(hsa_agent_t agent, void *data) {
    hsa_device_type_t type;
    HSA_CHECK(hsa_agent_get_info(agent, HSA_AGENT_INFO_DEVICE, &type));
    if (type != HSA_DEVICE_TYPE_GPU) return HSA_STATUS_SUCCESS;
    ((lab_gpu_t *)data)->agent = agent;
    return HSA_STATUS_INFO_BREAK;
}

static hsa_status_t find_kernarg(hsa_region_t region, void *data) {
    hsa_region_segment_t seg;
    HSA_CHECK(hsa_region_get_info(region, HSA_REGION_INFO_SEGMENT, &seg));
    if (seg != HSA_REGION_SEGMENT_GLOBAL) return HSA_STATUS_SUCCESS;
    uint32_t flags;
    HSA_CHECK(hsa_region_get_info(region, HSA_REGION_INFO_GLOBAL_FLAGS, &flags));
    if (!(flags & HSA_REGION_GLOBAL_FLAG_KERNARG)) return HSA_STATUS_SUCCESS;
    *(hsa_region_t *)data = region;
    return HSA_STATUS_INFO_BREAK;
}

void lab_init(lab_gpu_t *gpu) {
    memset(gpu, 0, sizeof *gpu);
    /* /dev/kfd is the AMD kernel driver's interface; without it ROCr finds no GPU. */
    int fd = open("/dev/kfd", O_RDWR);
    if (fd < 0) {
        fprintf(stderr, "no AMD GPU agent: /dev/kfd is not available on this machine.\n"
                        "This program runs on a Linux host with an AMD GPU and the amdgpu driver;\n"
                        "the simulator version of each example (examples/NN_*/sim) runs anywhere.\n");
        exit(LAB_NO_GPU_EXIT);
    }
    close(fd);
    if (hsa_init() != HSA_STATUS_SUCCESS) {
        fprintf(stderr, "no AMD GPU agent: hsa_init failed.\n");
        exit(LAB_NO_GPU_EXIT);
    }
    hsa_status_t s = hsa_iterate_agents(find_gpu, gpu);
    if (s != HSA_STATUS_INFO_BREAK) {
        fprintf(stderr, "no AMD GPU agent: HSA found no GPU device.\n");
        hsa_shut_down();
        exit(LAB_NO_GPU_EXIT);
    }
    HSA_CHECK(hsa_agent_get_info(gpu->agent, HSA_AGENT_INFO_NAME, gpu->name));
    HSA_CHECK(hsa_agent_get_info(gpu->agent, HSA_AGENT_INFO_QUEUE_MIN_SIZE, &gpu->queue_min_size));
    HSA_CHECK(hsa_agent_get_info(gpu->agent, HSA_AGENT_INFO_QUEUE_MAX_SIZE, &gpu->queue_max_size));
    HSA_CHECK(hsa_agent_iterate_regions(gpu->agent, find_kernarg, &gpu->kernarg));
    HSA_CHECK(hsa_system_get_info(HSA_SYSTEM_INFO_TIMESTAMP_FREQUENCY, &gpu->timestamp_hz));
}

/* ---- code object loading ------------------------------------------------- */

void lab_load_kernel(const lab_gpu_t *gpu, const char *path, const char *symbol, lab_kernel_t *k) {
    memset(k, 0, sizeof *k);
    FILE *f = fopen(path, "rb");
    if (!f) {
        fprintf(stderr, "cannot open %s (build it with `make hw`)\n", path);
        exit(1);
    }
    fseek(f, 0, SEEK_END);
    long n = ftell(f);
    fseek(f, 0, SEEK_SET);
    char *data = malloc((size_t)n);
    if (!data || fread(data, 1, (size_t)n, f) != (size_t)n) {
        fprintf(stderr, "cannot read %s\n", path);
        exit(1);
    }
    fclose(f);

    HSA_CHECK(hsa_code_object_reader_create_from_memory(data, (size_t)n, &k->reader));
    HSA_CHECK(hsa_executable_create_alt(HSA_PROFILE_FULL, HSA_DEFAULT_FLOAT_ROUNDING_MODE_DEFAULT, NULL,
                                        &k->executable));
    HSA_CHECK(hsa_executable_load_agent_code_object(k->executable, gpu->agent, k->reader, NULL, NULL));
    HSA_CHECK(hsa_executable_freeze(k->executable, NULL));

    char kd[256];
    snprintf(kd, sizeof kd, "%s.kd", symbol); /* the kernel descriptor symbol */
    hsa_executable_symbol_t sym;
    HSA_CHECK(hsa_executable_get_symbol_by_name(k->executable, kd, &gpu->agent, &sym));
    HSA_CHECK(hsa_executable_symbol_get_info(sym, HSA_EXECUTABLE_SYMBOL_INFO_KERNEL_OBJECT, &k->kernel_object));
    HSA_CHECK(hsa_executable_symbol_get_info(sym, HSA_EXECUTABLE_SYMBOL_INFO_KERNEL_KERNARG_SEGMENT_SIZE,
                                             &k->kernarg_size));
    HSA_CHECK(hsa_executable_symbol_get_info(sym, HSA_EXECUTABLE_SYMBOL_INFO_KERNEL_GROUP_SEGMENT_SIZE,
                                             &k->group_size));
    HSA_CHECK(hsa_executable_symbol_get_info(sym, HSA_EXECUTABLE_SYMBOL_INFO_KERNEL_PRIVATE_SEGMENT_SIZE,
                                             &k->private_size));
    free(data);
}

/* ---- queues and packets -------------------------------------------------- */

hsa_queue_t *lab_queue_create(const lab_gpu_t *gpu, uint32_t size) {
    uint32_t pow2 = 1;
    while (pow2 < size) pow2 <<= 1; /* HSA queue sizes are powers of two */
    if (pow2 < gpu->queue_min_size) pow2 = gpu->queue_min_size;
    if (pow2 > gpu->queue_max_size) pow2 = gpu->queue_max_size;
    hsa_queue_t *q = NULL;
    /* ROCr: AqlQueue::AqlQueue -> driver().CreateQueue(HSA_QUEUE_COMPUTE_AQL) ->
       libhsakmt hsaKmtCreateQueue -> ioctl(AMDKFD_IOC_CREATE_QUEUE) -> doorbell page mmap. */
    HSA_CHECK(hsa_queue_create(gpu->agent, pow2, HSA_QUEUE_TYPE_SINGLE, NULL, NULL, UINT32_MAX, UINT32_MAX, &q));
    return q;
}

void *lab_kernarg_alloc(const lab_gpu_t *gpu, size_t size) {
    if (size == 0) return NULL;
    void *p = NULL;
    HSA_CHECK(hsa_memory_allocate(gpu->kernarg, size, &p));
    memset(p, 0, size);
    return p;
}

void lab_dispatch_body(hsa_kernel_dispatch_packet_t *p, const lab_kernel_t *k, uint32_t grid,
                       uint16_t group, void *kernarg, hsa_signal_t completion) {
    memset(p, 0, sizeof *p); /* reserved fields must be 0 */
    p->workgroup_size_x = group;
    p->workgroup_size_y = 1;
    p->workgroup_size_z = 1;
    p->grid_size_x = grid;
    p->grid_size_y = 1;
    p->grid_size_z = 1;
    p->private_segment_size = k->private_size;
    p->group_segment_size = k->group_size;
    p->kernel_object = k->kernel_object;
    p->kernarg_address = kernarg;
    p->completion_signal = completion;
}

void lab_publish(hsa_queue_t *q, const hsa_kernel_dispatch_packet_t *body, uint16_t header,
                 uint16_t setup, lab_launch_t *out) {
    lab_launch_t l;
    memset(&l, 0, sizeof l);

    /* 1. Reserve a packet ID (= the write index before the increment). */
    l.index = hsa_queue_add_write_index_screlease(q, 1);
    uint64_t ticks;
    hsa_system_get_info(HSA_SYSTEM_INFO_TIMESTAMP, &ticks);
    l.t_reserve = ticks;

    /* 2. Back-pressure: the slot is free only once the packet processor has
          moved its read index past the packet that used it one lap ago. */
    while (l.index - hsa_queue_load_read_index_scacquire(q) >= q->size) {
    }

    /* 3. Write the body. The header stays INVALID, so the CP ignores the slot. */
    hsa_kernel_dispatch_packet_t *slot =
        (hsa_kernel_dispatch_packet_t *)q->base_address + (l.index & (q->size - 1));
    memcpy((char *)slot + 4, (const char *)body + 4, sizeof *slot - 4);
    l.slot = slot;

    /* 4. Publish: header and setup in one 32-bit store with release order, so
          every byte above is visible before the packet becomes valid. */
    __atomic_store_n((uint32_t *)slot, (uint32_t)header | (uint32_t)setup << 16, __ATOMIC_RELEASE);
    hsa_system_get_info(HSA_SYSTEM_INFO_TIMESTAMP, &ticks);
    l.t_header = ticks;

    /* 5. Doorbell: tell the packet processor the newest packet ID. ROCr turns
          this into *(hardware_doorbell_ptr) = index, an MMIO write. */
    hsa_signal_store_screlease(q->doorbell_signal, (hsa_signal_value_t)l.index);
    hsa_system_get_info(HSA_SYSTEM_INFO_TIMESTAMP, &ticks);
    l.t_doorbell = ticks;

    if (out) *out = l;
}

void lab_wait(hsa_signal_t s) {
    while (hsa_signal_wait_scacquire(s, HSA_SIGNAL_CONDITION_LT, 1, UINT64_MAX, HSA_WAIT_STATE_BLOCKED) >= 1) {
    }
}

uint64_t lab_ticks_to_ns(const lab_gpu_t *gpu, uint64_t ticks) {
    return (uint64_t)((double)ticks * 1e9 / (double)gpu->timestamp_hz);
}

uint64_t lab_now_ns(const lab_gpu_t *gpu) {
    uint64_t ticks;
    HSA_CHECK(hsa_system_get_info(HSA_SYSTEM_INFO_TIMESTAMP, &ticks));
    return lab_ticks_to_ns(gpu, ticks);
}

/* ---- flags ----------------------------------------------------------------- */

const char *lab_opt(int argc, char **argv, const char *name, const char *def) {
    size_t n = strlen(name);
    for (int i = 1; i < argc; i++) {
        const char *a = argv[i];
        if (a[0] != '-') continue;
        a += (a[1] == '-') ? 2 : 1;
        if (strncmp(a, name, n) != 0) continue;
        if (a[n] == '=') return a + n + 1;
        if (a[n] == '\0' && i + 1 < argc) return argv[i + 1];
    }
    return def;
}

long lab_opt_int(int argc, char **argv, const char *name, long def) {
    const char *v = lab_opt(argc, argv, name, NULL);
    if (!v) return def;
    char *end;
    long x = strtol(v, &end, 0);
    if (*v == '\0' || *end != '\0') {
        fprintf(stderr, "error: -%s wants a number, got \"%s\"\n", name, v);
        exit(1);
    }
    return x;
}
