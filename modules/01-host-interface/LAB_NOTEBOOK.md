# Module 1 lab notebook

One entry per experiment. Keep the raw numbers. A wrong prediction you can
explain is worth more than a right one you can't.

Template:

```markdown
## <date> — <short title>

**Question.** What do I want to find out?

**Prediction.** What do I expect, and why?

**Change.** Command line, flags, or code edit (file:line).

**Numbers.**
| config | metric | value |
| --- | --- | --- |

**Explanation.** Why the numbers came out this way. Which component, message
or rule (spec section) causes it?

**Real hardware.** What would differ on a real GPU (see README §5)?
```

---

## Example: 2026-12-28 — Where does a host-memory ring pay?

**Question.** Is an AQL ring in host memory slower than one in HBM?

**Prediction.** Yes: the CP's 64-byte fetch has to cross PCIe.

**Change.** `bin/doorbell_sniffer_sim` vs `bin/doorbell_sniffer_sim -host`, and
`bin/ring_sweep_sim`.

**Numbers.**
| config | metric | value |
| --- | --- | --- |
| HBM ring | packet fetch | 98 ns |
| host ring | packet fetch | 702 ns |
| HBM ring, 64 slots, 64 launches | ns between doorbells | 1898 |
| host ring, 64 slots, 64 launches | ns between doorbells | 1.0 |
| both | ns between completions | 1916 |

**Explanation.** Each fetch is 7× slower, but with an HBM ring the host has
to upload every packet into device memory before it can ring the doorbell.
With a host ring, publishing is a CPU store, so all doorbells go out at once
and the CP fetches 4 ahead. Both cases end up limited by the GPU's ~1.9 µs per
kernel (barrier bit), so the total time is the same. Part of the prediction
was wrong: the fetch is slower, but the launch is not.

**Real hardware.** ROCr's default *is* the host ring
(`HSA_ALLOCATE_QUEUE_DEV_MEM=1` selects device memory). Compare with
`bin/ring_sweep_hw` on an AMD GPU.

---
