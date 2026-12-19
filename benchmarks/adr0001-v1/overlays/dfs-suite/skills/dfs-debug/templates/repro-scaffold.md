# Minimal Reproduction Scaffolds (`templates/repro-scaffold.md`)

Standalone reproduction templates for isolating Track 2 bugs before touching production code. For Track 1.5 static contract bugs, write the failing test directly in `tests/` instead of using `scratch/`.

## 1. Python Minimal Repro (`scratch/repro.py`)

```python
#!/usr/bin/env python3
"""Minimal reproduction for [Bug Summary].
Expected: [Expected behavior]
Actual: [Observed failure / exception]
"""


def test_reproduce() -> None:
    # 1. Arrange: minimal inputs and preconditions
    input_data = ...

    # 2. Act: invoke the failing code path
    result = ...

    # 3. Assert: fails while bug is present
    assert result == expected, f"Bug reproduced: got {result!r}"


if __name__ == "__main__":
    test_reproduce()
```

## 2. Go Minimal Repro (`scratch/repro_test.go`)

```go
package repro_test

import "testing"

func TestBugReproduction(t *testing.T) {
	// 1. Arrange: isolated inputs
	// 2. Act: call target function
	// 3. Assert: verify expected failure while bug exists
	t.Fatalf("Bug reproduced: unexpected failure")
}
```

## 3. Node / TypeScript Minimal Repro (`scratch/repro.ts`)

```typescript
import assert from "node:assert/strict";

async function reproduce(): Promise<void> {
  // 1. Arrange
  // 2. Act
  // 3. Assert
  assert.fail("Bug reproduced");
}

reproduce().catch((err) => {
  console.error("Bug reproduced:", err);
  process.exit(1);
});
```

## Invariants
1. **Zero Production Mutation**: Do not edit production code until the repro fails reliably with the exact reported error.
2. **Minimal Dependency**: Keep the script self-contained with minimal external setup.
3. **Regression Promotion**: After fixing the root cause, promote the repro into a permanent test under `tests/` and delete `scratch/`.
