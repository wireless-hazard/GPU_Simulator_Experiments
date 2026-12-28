/*
 * hsa_lab.h: the HSA runtime steps shared by the Module 1 C examples.
 *
 * Each function is one step of the user-mode queue protocol (HSA Platform
 * System Architecture 1.2, sections 2.8 and 2.9), written out explicitly so it
 * can be compared with what MGPUSim's runtime and driver do for you:
 *
 *   lab_init            find the GPU agent             (hsa_init, hsa_iterate_agents)
 *   lab_load_kernel     load a .hsaco, get the kernel   (code object reader + executable)
 *   lab_queue_create    create a user-mode AQL queue    (hsa_queue_create -> ROCr -> KFD ioctl)
 *   lab_publish         reserve a slot, write the packet, store the header last,
 *                       ring the doorbell               (the four steps of a launch)
 *
 * These programs compile anywhere ROCm is installed but need an AMD GPU and
 * /dev/kfd to run. Without one, lab_init prints why and exits with status 2.
 */
#ifndef MODULE1_HSA_LAB_H
#define MODULE1_HSA_LAB_H

#include <hsa/hsa.h>
#include <hsa/hsa_ext_amd.h>

#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>

#define LAB_NO_GPU_EXIT 2

/* The Makefile sets this to the absolute path of kernels/empty.hsaco. */
#ifndef LAB_DEFAULT_HSACO
#define LAB_DEFAULT_HSACO "kernels/empty.hsaco"
#endif

/* Abort with the HSA error string if an HSA call fails. */
#define HSA_CHECK(call)                                                                      \
    do {                                                                                     \
        hsa_status_t s_ = (call);                                                            \
        if (s_ != HSA_STATUS_SUCCESS && s_ != HSA_STATUS_INFO_BREAK) {                       \
            const char *msg_ = NULL;                                                         \
            hsa_status_string(s_, &msg_);                                                    \
            fprintf(stderr, "%s:%d: %s failed: %s\n", __FILE__, __LINE__, #call,             \
                    msg_ ? msg_ : "unknown error");                                          \
            exit(1);                                                                         \
        }                                                                                    \
    } while (0)

typedef struct {
    hsa_agent_t agent;
    char name[64];             /* e.g. gfx942 */
    uint32_t queue_min_size;   /* packets */
    uint32_t queue_max_size;   /* packets */
    hsa_region_t kernarg;      /* memory for kernel arguments */
    uint64_t timestamp_hz;     /* HSA system timestamp frequency */
} lab_gpu_t;

typedef struct {
    uint64_t kernel_object;    /* address of the kernel descriptor: goes into the packet */
    uint32_t kernarg_size;     /* bytes the kernel reads at kernarg_address */
    uint32_t group_size;       /* static LDS bytes */
    uint32_t private_size;     /* scratch bytes per work-item */
    hsa_executable_t executable;
    hsa_code_object_reader_t reader;
} lab_kernel_t;

/* What happened during one lab_publish. Times are HSA system timestamp ticks
   (convert with lab_ticks_to_ns), the same clock the GPU profiler uses. */
typedef struct {
    uint64_t index;            /* packet ID = write index before the increment */
    void *slot;                /* ring slot the packet was written to */
    uint64_t t_reserve, t_header, t_doorbell;
} lab_launch_t;

/* Initialize HSA and pick the first GPU agent. Exits with LAB_NO_GPU_EXIT if none. */
void lab_init(lab_gpu_t *gpu);

/* Load a code object file and look up "<symbol>.kd". */
void lab_load_kernel(const lab_gpu_t *gpu, const char *path, const char *symbol, lab_kernel_t *k);

/* Create an AQL queue of `size` packets (rounded up to a power of two). */
hsa_queue_t *lab_queue_create(const lab_gpu_t *gpu, uint32_t size);

/* Allocate a zeroed kernel argument buffer (NULL if size is 0). */
void *lab_kernarg_alloc(const lab_gpu_t *gpu, size_t size);

/*
 * Publish one kernel dispatch packet:
 *   1. reserve a packet ID:   hsa_queue_add_write_index_screlease(q, 1)
 *   2. wait for a free slot:  while (id - read_index >= size)       <- ring full: back-pressure
 *   3. write the body into base_address + (id % size) * 64, header left INVALID
 *   4. store header+setup with one 32-bit release store              <- packet becomes valid
 *   5. ring the doorbell:     hsa_signal_store_screlease(doorbell, id) <- MMIO write in ROCr
 * `body` provides every field except header/setup.
 */
void lab_publish(hsa_queue_t *q, const hsa_kernel_dispatch_packet_t *body, uint16_t header,
                 uint16_t setup, lab_launch_t *out);

/* Fill a dispatch body for a 1-D launch of `k`. */
void lab_dispatch_body(hsa_kernel_dispatch_packet_t *p, const lab_kernel_t *k, uint32_t grid,
                       uint16_t group, void *kernarg, hsa_signal_t completion);

/* Wait until signal < 1 (the CP decrements the completion signal when the kernel is done). */
void lab_wait(hsa_signal_t s);

/* Current HSA system time in ns. */
uint64_t lab_now_ns(const lab_gpu_t *gpu);

/* Convert HSA system timestamp ticks to ns. */
uint64_t lab_ticks_to_ns(const lab_gpu_t *gpu, uint64_t ticks);

/* Small "-name value" / "-name=value" flag parser, matching Go's flag syntax. */
const char *lab_opt(int argc, char **argv, const char *name, const char *def);
long lab_opt_int(int argc, char **argv, const char *name, long def);

#endif
