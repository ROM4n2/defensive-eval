# Performance Profiling, Race Detection & SQL Query Plans (`references/perf.md`)

Load this reference when `dfs-debug` is investigating latency spikes, throughput bottlenecks, memory leaks, data races, or slow database queries.

---

## 1. Physical Measurement Invariant (MUST)

> Never claim a performance improvement without physical before-and-after benchmark numbers measured from the **identical command and host environment**. Speculative optimizations without profiling receipts are prohibited. Zero data races (`-race` / TSan) are permitted.

There is no bundled benchmark runner: use the language's own tooling below and quote its raw output.

---

## 2. Multi-Language Profiling Matrix

### Go Profiling Protocol (MUST)
- **Multi-run baseline**: `go test -bench=. -benchmem -count=5 ./...` (compare with `benchstat`)
- **Race detection**: `go test -race ./...` (exit `0`, zero warnings)
- **Heap escape analysis**: `go build -gcflags="-m -m" ./... 2>&1 | grep "escapes to heap"`
- **CPU & memory profiles**:
  ```bash
  go test -bench=BenchmarkTarget -cpuprofile=cpu.pprof -memprofile=mem.pprof
  go tool pprof -top cpu.pprof
  ```
- **Done when**: `go test -race` exits `0` and before/after `ns/op` + `allocs/op` deltas are recorded.

### Python Profiling Protocol
- **Micro-benchmark**: `pytest --benchmark-only --benchmark-autosave`
- **CPU hot-spot trace**: `python -m cProfile -s cumtime script.py | head -n 25`
- **Memory leak snapshot**: `tracemalloc` top-10 allocation diff across repeated iterations.
- **Done when**: Hot-spot functions identified with cumulative CPU or allocation receipts and identical before/after timings recorded.

### C++ Profiling Protocol
- **Google Benchmark**: `cmake --build build --target run_benchmarks && ./build/benchmarks`
- **Sanitizers**: `g++ -fsanitize=address,undefined -g ...` (or `-fsanitize=thread` for races)
- **Valgrind**: Verify `0 errors from 0 contexts` for memory leak checks.
- **Done when**: ASan/UBSan/TSan/Valgrind exits cleanly with 0 errors and before/after throughput numbers are recorded.

### SQL Query Plan Protocol (MySQL / PostgreSQL / SQLite)
- **Execution plan**: `EXPLAIN ANALYZE SELECT ...` (MySQL/Postgres) or `EXPLAIN QUERY PLAN SELECT ...` (SQLite); `EXPLAIN FORMAT=TREE SELECT ...` for MySQL trees.
- **Index rules**:
  - Access type MUST be `ref`, `eq_ref`, `range`, or `SEARCH ... USING INDEX` — zero `ALL` / `SCAN` full-table scans on tables `> 10k` rows.
  - Prefer covering indexes (`Using index` / `USING COVERING INDEX`) on hot read paths.
- **Done when**: Before/after query plans are captured confirming elimination of full-table scans and measured latency reduction.

---

## 3. Performance Anti-Patterns

| Rationalization | Hazard | Guard (MUST) |
|---|---|---|
| *"This rewrite looks faster, so I'll skip benchmarks."* | Intuitive edits often regress cache locality or branch prediction. | Present concrete before/after `ns/op` or latency receipts from identical commands. |
| *"The data race is just a benign counter read."* | Undefined behavior and silent corruption under Go/C++ memory models. | Zero-race invariant: `-race` / TSan MUST exit `0` with 0 warnings. |
| *"I'll optimize this helper taking 0.1% of CPU."* | Amdahl's Law trap adds complexity for zero system gain. | Profile first; optimize only verified hot paths. |
| *"One run dropped latency by 20%, so we're done."* | OS jitter, CPU scaling, and warmup noise falsify single runs. | Run repeated samples (`-count=5`) and compare statistically (`benchstat`). |

---

## 4. Performance Optimization Report Schema

A speedup claim backed by only one run is not a result; always fill both Before and After columns from identical commands:

```markdown
# Performance Optimization Report: [Component Name]

> **Runtime**: [Go / Python / C++ / SQL]
> **Host Environment**: [OS, CPU, Cores, Memory]
> **Baseline Commit**: `[commit_sha]`

## 1. Core Metrics Delta
| Metric | Before | After | Delta / Speedup | Verification |
|---|---|---|---|---|
| **Latency (p50 / avg)** | 480 ns/op | 62 ns/op | 7.74x faster | `-count=5` / `benchstat` |
| **Latency (p99)** | 1,420 ns/op | 185 ns/op | 7.67x faster | Verified |
| **Throughput / QPS** | 24,000 ops/s | 178,000 ops/s | +641% | Verified |
| **Memory Allocations** | 38 allocs/op | 0 allocs/op | Zero heap alloc | `-benchmem` |
| **Data Race Status** | Clean | Clean | Pass | `-race` exit 0 |

## 2. Bottleneck Root Cause & Mechanism
- **Bottleneck**: [e.g. Heap escape via interface boxing / global mutex contention / missing composite index]
- **Remediation**: [e.g. Preallocated buffer / sharded lock / covering index]

## 3. Regression Guard
- Benchmark registered at: `tests/bench_<component>_test.*`
- Threshold / invariant: [e.g. Latency < 250 ns/op; 0 allocs/op; `EXPLAIN` uses index]
```
