# Project instructions

This repo studies AMD GPU internals with MGPUSim (submodule `mgpusim/`, MI300X / gfx942).
Study modules live in `modules/NN-topic/`, following `AMD-GPU-internals-study-plan.md`.

## Examples: always in pairs
Every example has two versions, side by side:
- `examples/NN_name/sim/`: Go program that runs on MGPUSim (shared helpers in `internal/lab/`).
- `examples/NN_name/hw/`: equivalent C program against the real HSA runtime (ROCm in `$ROCM_PATH`),
  doing the same steps. Where both can print the same thing, the outputs must match exactly
  (add a `make check` diff).

A pair is done when:
- `make sim` and `make hw` build (C with `-Wall -Wextra -Werror`);
- the sim version runs and its numbers in the README come from a real run;
- the C version exits with code 2 and a clear message when no AMD GPU (`/dev/kfd`) is present.

## Documentation
- Each module has a README (concepts, real-hardware path, MGPUSim path, what MGPUSim simplifies,
  exercises, sources) and a LAB_NOTEBOOK.md.
- Source links are pinned to a commit or tag, and URLs are checked before they are cited.
