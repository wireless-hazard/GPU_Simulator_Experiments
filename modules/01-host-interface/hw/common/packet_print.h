/*
 * packet_print.h: annotated view of an AQL kernel dispatch packet.
 *
 * C twin of internal/lab/packet.go. The output is byte-for-byte identical,
 * so `make check` can diff the Go (simulator) and C (real HSA) versions of
 * example 01. The struct is the real one from ROCm's hsa.h.
 */
#ifndef MODULE1_PACKET_PRINT_H
#define MODULE1_PACKET_PRINT_H

#include <hsa/hsa.h>

#include <inttypes.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>

#define AQL_PACKET_BYTES 64

/* The real packet must be the 64 bytes HSA SysArch 1.2 Table 2-7 defines. */
_Static_assert(sizeof(hsa_kernel_dispatch_packet_t) == AQL_PACKET_BYTES, "AQL packets are 64 bytes");

typedef struct {
    const char *name; /* HSA field name (Table 2-7) */
    int offset;       /* byte offset */
    int size;         /* bytes */
    int hex;          /* print in hex */
} aql_field_t;

static const aql_field_t aql_fields[] = {
    {"header", 0, 2, 1},
    {"setup", 2, 2, 1},
    {"workgroup_size_x", 4, 2, 0},
    {"workgroup_size_y", 6, 2, 0},
    {"workgroup_size_z", 8, 2, 0},
    {"reserved0", 10, 2, 1},
    {"grid_size_x", 12, 4, 0},
    {"grid_size_y", 16, 4, 0},
    {"grid_size_z", 20, 4, 0},
    {"private_segment_size", 24, 4, 0},
    {"group_segment_size", 28, 4, 0},
    {"kernel_object", 32, 8, 1},
    {"kernarg_address", 40, 8, 1},
    {"reserved2", 48, 8, 1},
    {"completion_signal", 56, 8, 1},
};

/* Check the table against the compiler's layout of hsa_kernel_dispatch_packet_t. */
#define AQL_AT(field, off) _Static_assert(offsetof(hsa_kernel_dispatch_packet_t, field) == (off), #field)
AQL_AT(header, 0);
AQL_AT(setup, 2);
AQL_AT(workgroup_size_x, 4);
AQL_AT(workgroup_size_y, 6);
AQL_AT(workgroup_size_z, 8);
AQL_AT(reserved0, 10);
AQL_AT(grid_size_x, 12);
AQL_AT(grid_size_y, 16);
AQL_AT(grid_size_z, 20);
AQL_AT(private_segment_size, 24);
AQL_AT(group_segment_size, 28);
AQL_AT(kernel_object, 32);
AQL_AT(kernarg_address, 40);
AQL_AT(reserved2, 48);
AQL_AT(completion_signal, 56);
#undef AQL_AT

static const char *const aql_type_names[] = {"VENDOR_SPECIFIC", "INVALID", "KERNEL_DISPATCH",
                                             "BARRIER_AND", "AGENT_DISPATCH", "BARRIER_OR"};
static const char *const aql_scope_names[] = {"NONE", "AGENT", "SYSTEM", "RESERVED"};

/* Number of grid dimensions, computed the way MGPUSim's runtime does. */
static inline uint16_t aql_dimensions(const uint32_t grid[3], const uint16_t group[3]) {
    uint16_t dims = 1;
    for (int axis = 1; axis < 3; axis++)
        if (grid[axis] > 1 || group[axis] > 1) dims = (uint16_t)(axis + 1);
    return dims;
}

/* Build the 16-bit header from the HSA enum positions (hsa.h, hsa_packet_header_t). */
static inline uint16_t aql_header(int barrier, hsa_fence_scope_t acquire, hsa_fence_scope_t release) {
    return (uint16_t)((HSA_PACKET_TYPE_KERNEL_DISPATCH << HSA_PACKET_HEADER_TYPE) |
                      ((barrier ? 1 : 0) << HSA_PACKET_HEADER_BARRIER) |
                      (acquire << HSA_PACKET_HEADER_SCACQUIRE_FENCE_SCOPE) |
                      (release << HSA_PACKET_HEADER_SCRELEASE_FENCE_SCOPE));
}

static inline void aql_print_packet(FILE *w, const uint8_t data[AQL_PACKET_BYTES]) {
    fprintf(w, "AQL kernel dispatch packet (%d bytes, little-endian)\n\n", AQL_PACKET_BYTES);
    fprintf(w, "offset  size  bits     field                 value\n");
    fprintf(w, "------  ----  -------  --------------------  ------------------\n");
    for (size_t i = 0; i < sizeof aql_fields / sizeof aql_fields[0]; i++) {
        const aql_field_t *f = &aql_fields[i];
        uint64_t v = 0;
        for (int b = f->size - 1; b >= 0; b--) v = v << 8 | data[f->offset + b];
        char bits[16];
        snprintf(bits, sizeof bits, "%d:%d", (f->offset + f->size) * 8 - 1, f->offset * 8);
        fprintf(w, "%6d  %4d  %-7s  %-20s  ", f->offset, f->size, bits, f->name);
        if (f->hex)
            fprintf(w, "0x%0*" PRIx64 "\n", f->size * 2, v);
        else
            fprintf(w, "%" PRIu64 "\n", v);
    }

    uint16_t header = (uint16_t)(data[0] | data[1] << 8);
    uint16_t setup = (uint16_t)(data[2] | data[3] << 8);
    unsigned type = header >> HSA_PACKET_HEADER_TYPE & 0xff;
    unsigned acq = header >> HSA_PACKET_HEADER_SCACQUIRE_FENCE_SCOPE & 3;
    unsigned rel = header >> HSA_PACKET_HEADER_SCRELEASE_FENCE_SCOPE & 3;
    fprintf(w, "\nheader 0x%04x\n", header);
    fprintf(w, "  type     bits 7:0    = %u (%s)\n", type, type < 6 ? aql_type_names[type] : "RESERVED");
    fprintf(w, "  barrier  bit  8      = %u\n", header >> HSA_PACKET_HEADER_BARRIER & 1u);
    fprintf(w, "  acquire  bits 10:9   = %u (%s)\n", acq, aql_scope_names[acq]);
    fprintf(w, "  release  bits 12:11  = %u (%s)\n", rel, aql_scope_names[rel]);
    fprintf(w, "  reserved bits 15:13  = %u\n", header >> 13u);
    fprintf(w, "setup 0x%04x\n", setup);
    fprintf(w, "  dimensions bits 1:0  = %u\n", setup & 3u);

    fprintf(w, "\nraw bytes\n");
    for (int row = 0; row < AQL_PACKET_BYTES; row += 16) {
        fprintf(w, "  %02x:", row);
        for (int i = row; i < row + 16; i++) fprintf(w, " %02x", data[i]);
        fprintf(w, "\n");
    }
    fprintf(w, "hex ");
    for (int i = 0; i < AQL_PACKET_BYTES; i++) fprintf(w, "%02x", data[i]);
    fprintf(w, "\n");
}

/* One line of 128 hex digits, as example 02 prints and example 01 -decode reads. */
static inline void aql_print_hex(FILE *w, const void *packet) {
    const uint8_t *p = (const uint8_t *)packet;
    for (int i = 0; i < AQL_PACKET_BYTES; i++) fprintf(w, "%02x", p[i]);
}

/* Parse 128 hex digits (spaces allowed). Returns 0 on success. */
static inline int aql_parse_hex(const char *s, uint8_t out[AQL_PACKET_BYTES]) {
    int n = 0, hi = -1;
    for (; *s; s++) {
        int v;
        if (*s >= '0' && *s <= '9') v = *s - '0';
        else if (*s >= 'a' && *s <= 'f') v = *s - 'a' + 10;
        else if (*s >= 'A' && *s <= 'F') v = *s - 'A' + 10;
        else if (*s == ' ' || *s == '\t' || *s == '\n') continue;
        else return -1;
        if (hi < 0) {
            hi = v;
        } else {
            if (n == AQL_PACKET_BYTES) return -1;
            out[n++] = (uint8_t)(hi << 4 | v);
            hi = -1;
        }
    }
    return n == AQL_PACKET_BYTES && hi < 0 ? 0 : -1;
}

#endif
