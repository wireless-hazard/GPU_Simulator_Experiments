/*
 * packet_anatomy.c: example 01 on the real HSA definitions.
 *
 * Builds one hsa_kernel_dispatch_packet_t (ROCm's hsa.h) from the same flags
 * as the Go version (../sim/main.go) and prints its 64 bytes. It needs only
 * the header: no GPU, no library. `make check` diffs its output with Go's.
 *
 *   ./packet_anatomy
 *   ./packet_anatomy -grid 1024,768,1 -wg 16,16,1 -lds 4096
 *   ./packet_anatomy -decode 020b0100...
 *
 * On a real GPU the runtime does exactly this in
 * rocm-systems/projects/clr/rocclr/device/rocm/rocvirtual.cpp
 * (VirtualGPU::submitKernelInternal fills `dispatchPacket`).
 */
#include "../../../hw/common/packet_print.h"

#include <stdlib.h>
#include <strings.h>

static const char *opt(int argc, char **argv, const char *name, const char *def) {
    size_t n = strlen(name);
    for (int i = 1; i < argc; i++) {
        const char *a = argv[i];
        if (a[0] != '-') continue;
        a += (a[1] == '-') ? 2 : 1; /* -name or --name, like Go's flag package */
        if (strncmp(a, name, n) != 0) continue;
        if (a[n] == '=') return a + n + 1;
        if (a[n] == '\0') {
            if (strcmp(name, "barrier") == 0) return "true"; /* bare boolean flag */
            if (i + 1 < argc) return argv[i + 1];
        }
    }
    return def;
}

static uint64_t number(const char *s) {
    char *end;
    uint64_t v = strtoull(s, &end, 0);
    if (*s == '\0' || *end != '\0') {
        fprintf(stderr, "error: bad number \"%s\"\n", s);
        exit(1);
    }
    return v;
}

static void triple(const char *s, uint64_t out[3]) {
    char buf[128];
    snprintf(buf, sizeof buf, "%s", s);
    char *save = NULL, *tok = strtok_r(buf, ",", &save);
    for (int i = 0; i < 3; i++) {
        if (!tok) {
            fprintf(stderr, "error: want x,y,z, got \"%s\"\n", s);
            exit(1);
        }
        out[i] = number(tok);
        tok = strtok_r(NULL, ",", &save);
    }
}

static hsa_fence_scope_t scope(const char *s) {
    if (strcasecmp(s, "none") == 0) return HSA_FENCE_SCOPE_NONE;
    if (strcasecmp(s, "agent") == 0) return HSA_FENCE_SCOPE_AGENT;
    if (strcasecmp(s, "system") == 0) return HSA_FENCE_SCOPE_SYSTEM;
    fprintf(stderr, "error: unknown fence scope \"%s\" (want none, agent or system)\n", s);
    exit(1);
}

int main(int argc, char **argv) {
    uint8_t bytes[AQL_PACKET_BYTES];
    const char *decode = opt(argc, argv, "decode", "");
    if (*decode) {
        if (aql_parse_hex(decode, bytes) != 0) {
            fprintf(stderr, "error: -decode wants 128 hex digits\n");
            return 1;
        }
        printf("decoded from -decode\n");
        aql_print_packet(stdout, bytes);
        return 0;
    }

    uint64_t g[3], w[3];
    triple(opt(argc, argv, "grid", "256,1,1"), g);
    triple(opt(argc, argv, "wg", "64,1,1"), w);
    uint32_t grid[3] = {(uint32_t)g[0], (uint32_t)g[1], (uint32_t)g[2]};
    uint16_t group[3] = {(uint16_t)w[0], (uint16_t)w[1], (uint16_t)w[2]};
    const char *barrier = opt(argc, argv, "barrier", "true");

    hsa_kernel_dispatch_packet_t p;
    memset(&p, 0, sizeof p); /* reserved fields must be 0 */
    p.header = aql_header(strcmp(barrier, "false") != 0 && strcmp(barrier, "0") != 0,
                          scope(opt(argc, argv, "acquire", "agent")),
                          scope(opt(argc, argv, "release", "agent")));
    p.setup = (uint16_t)(aql_dimensions(grid, group) << HSA_KERNEL_DISPATCH_PACKET_SETUP_DIMENSIONS);
    p.workgroup_size_x = group[0];
    p.workgroup_size_y = group[1];
    p.workgroup_size_z = group[2];
    p.grid_size_x = grid[0];
    p.grid_size_y = grid[1];
    p.grid_size_z = grid[2];
    p.private_segment_size = (uint32_t)number(opt(argc, argv, "private", "0"));
    p.group_segment_size = (uint32_t)number(opt(argc, argv, "lds", "0"));
    p.kernel_object = number(opt(argc, argv, "kernel-object", "0x7f0000001000"));
    p.kernarg_address = (void *)(uintptr_t)number(opt(argc, argv, "kernarg", "0x7f0000002000"));
    p.completion_signal.handle = number(opt(argc, argv, "signal", "1"));

    memcpy(bytes, &p, sizeof bytes); /* x86-64 is little-endian, like the GPU */
    printf("built from flags\n");
    aql_print_packet(stdout, bytes);
    return 0;
}
