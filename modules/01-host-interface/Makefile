# Module 1: host interface, queues and doorbells.
#
#   make sim     build the simulator examples (Go)            -> bin/*_sim
#   make hw      build the real-hardware examples (C, HSA)    -> bin/*_hw, kernels/empty.hsaco
#   make check   build both and diff example 01's Go and C output
#   make run     run every simulator example once
#   make clean
#
# The hw programs need ROCm 10.2.0 to build (source ../../env.sh) and an AMD
# GPU to run, except packet_anatomy_hw, which only uses hsa.h and runs anywhere.

ROCM_PATH ?= /opt/rocm/core-10.2
GPU_ARCH  ?= gfx942
MODULE    := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))
REPO      := $(abspath $(MODULE)/../..)
BIN       := $(MODULE)/bin
HSACO     := $(MODULE)/kernels/empty.hsaco
LLVM      := $(ROCM_PATH)/lib/llvm/bin

CC      ?= gcc
CFLAGS  := -std=c11 -D_DEFAULT_SOURCE -O2 -Wall -Wextra -Werror -I$(ROCM_PATH)/include \
           -DLAB_DEFAULT_HSACO='"$(HSACO)"'
LDFLAGS := -L$(ROCM_PATH)/lib -Wl,-rpath,$(ROCM_PATH)/lib -lhsa-runtime64

SIM_EXAMPLES := 01_packet_anatomy 02_doorbell_sniffer 03_ring_sweep
HW_LIB       := hw/common/hsa_lab.c
HW_HEADERS   := hw/common/hsa_lab.h hw/common/packet_print.h

.PHONY: all sim hw check run clean

all: sim hw

sim:
	@mkdir -p $(BIN)
	go vet ./...
	go build -o $(BIN)/packet_anatomy_sim ./examples/01_packet_anatomy/sim
	go build -o $(BIN)/doorbell_sniffer_sim ./examples/02_doorbell_sniffer/sim
	go build -o $(BIN)/ring_sweep_sim ./examples/03_ring_sweep/sim

hw: $(BIN)/packet_anatomy_hw $(BIN)/doorbell_hw $(BIN)/ring_sweep_hw $(BIN)/timeline_hw $(HSACO)

# Example 01 only needs the packet definition from hsa.h: no library.
$(BIN)/packet_anatomy_hw: examples/01_packet_anatomy/hw/packet_anatomy.c hw/common/packet_print.h
	@mkdir -p $(BIN)
	$(CC) $(CFLAGS) -o $@ $<

$(BIN)/doorbell_hw: examples/02_doorbell_sniffer/hw/doorbell.c $(HW_LIB) $(HW_HEADERS)
	@mkdir -p $(BIN)
	$(CC) $(CFLAGS) -o $@ $< $(HW_LIB) $(LDFLAGS)

$(BIN)/ring_sweep_hw: examples/03_ring_sweep/hw/ring_sweep.c $(HW_LIB) $(HW_HEADERS)
	@mkdir -p $(BIN)
	$(CC) $(CFLAGS) -o $@ $< $(HW_LIB) $(LDFLAGS)

$(BIN)/timeline_hw: examples/04_launch_timeline/hw/timeline.c $(HW_LIB) $(HW_HEADERS)
	@mkdir -p $(BIN)
	$(CC) $(CFLAGS) -o $@ $< $(HW_LIB) $(LDFLAGS)

# gfx942 uses MGPUSim's own build script (same flags as its calibrated kernels).
# For another GPU, e.g. make hw GPU_ARCH=gfx90a, compile and unbundle directly.
$(HSACO): kernels/empty.cpp
ifeq ($(GPU_ARCH),gfx942)
	ROCM_PATH=$(ROCM_PATH) $(REPO)/mgpusim/amd/benchmarks/build-gfx942.sh $< $@
else
	$(LLVM)/clang++ --rocm-path=$(ROCM_PATH) --offload-arch=$(GPU_ARCH) --offload-device-only \
	    -O3 -x hip $< -o $@.bundle
	$(LLVM)/clang-offload-bundler --type=o --unbundle --targets=hipv4-amdgcn-amd-amdhsa--$(GPU_ARCH) \
	    --input=$@.bundle --output=$@
	rm -f $@.bundle
endif
	@$(LLVM)/llvm-readelf --notes $@ | grep -q 'empty_kernel.kd' || { echo "empty_kernel.kd missing in $@"; exit 1; }

# The Go and C versions of example 01 must print identical bytes.
CHECK_ARGS := "" "-grid 1024,768,1 -wg 16,16,1 -lds 4096 -private 64" \
              "-acquire system -release none -barrier=false" \
              "-grid 64,4,8 -wg 4,4,4 -signal 0x1234 -kernel-object 0xdeadbeef000"
check: sim $(BIN)/packet_anatomy_hw
	@set -e; for a in $(CHECK_ARGS); do \
	  diff <($(BIN)/packet_anatomy_sim $$a) <($(BIN)/packet_anatomy_hw $$a) >/dev/null && \
	    echo "same output: packet_anatomy $$a" || { echo "DIFFERENT: packet_anatomy $$a"; exit 1; }; \
	done; \
	hex=$$($(BIN)/packet_anatomy_sim | sed -n 's/^hex //p'); \
	diff <($(BIN)/packet_anatomy_sim -decode $$hex) <($(BIN)/packet_anatomy_hw -decode $$hex) >/dev/null && \
	  echo "same output: packet_anatomy -decode"

run: sim
	$(BIN)/packet_anatomy_sim
	$(BIN)/doorbell_sniffer_sim
	$(BIN)/ring_sweep_sim
	examples/04_launch_timeline/sim/run.sh

clean:
	rm -rf $(BIN) $(HSACO) examples/04_launch_timeline/sim/out

SHELL := /bin/bash
