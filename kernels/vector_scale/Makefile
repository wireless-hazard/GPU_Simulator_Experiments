# Build a HIP kernel into a gfx942 (MI300X / CDNA3) code object for MGPUSIM.
#
#   make            build vector_scale.hsaco
#   make install    copy it next to the Go experiment that embeds it
#   make disasm     write the gfx942 ISA listing to vector_scale.disasm
#   make notes      print the AMDGPU metadata (kernarg layout, VGPR/SGPR counts)
#
# Uses MGPUSIM's own build script so the flags match the ones used for its
# calibrated MI300X kernels. Requires ROCm 10.2.0 (see README).

ROCM_PATH ?= /opt/rocm/core-10.2
REPO_ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST)))/../..)
BUILD     := $(REPO_ROOT)/mgpusim/amd/benchmarks/build-gfx942.sh
LLVM      := $(ROCM_PATH)/lib/llvm/bin

NAME      := vector_scale
SRC       := $(NAME).cpp
HSACO     := $(NAME).hsaco
DISASM    := $(NAME).disasm
INSTALL_DIR := $(REPO_ROOT)/experiments/$(NAME)

# Extra compiler flags, e.g.  make HIP_FLAGS="-O1 -save-temps"
HIP_FLAGS ?=

.PHONY: all install disasm notes clean

all: $(HSACO)

$(HSACO): $(SRC) Makefile $(BUILD)
	ROCM_PATH="$(ROCM_PATH)" "$(BUILD)" "$<" "$@" $(HIP_FLAGS)

install: $(HSACO)
	cp $(HSACO) $(INSTALL_DIR)/$(HSACO)

disasm: $(HSACO)
	"$(LLVM)/llvm-objdump" --disassemble --symbolize-operands --mcpu=gfx942 $(HSACO) > $(DISASM)
	@echo "wrote $(DISASM)"

notes: $(HSACO)
	"$(LLVM)/llvm-readelf" --notes $(HSACO)

clean:
	rm -f $(HSACO) $(DISASM) *.o *.bc *.ll *.s *.cui *.hipfb
