# UI Visual Parity Reference (Lazy-Loaded)

Load this reference **only** when `reference_artifacts` includes visual/UI mockups (e.g., `.html` design files). Read the target mockup in full before writing or gating UI code.

## 1. Pre-Edit Artifact Extraction

Before modifying UI components, extract a concrete mapping from the mockup:
- **Design Tokens**: Exact hex colors, opacity values, spacing/padding steps, corner radii, typography scale (font family, size, weight, line-height), and border/elevation values. Never eyeball or approximate tokens.
- **Interactive & Edge States**: Enumerate every state shown or implied (`default`, `hover`/`focus`, `active`/`selected`, `disabled`, `empty`, `loading`, `error`) and its visual delta.
- **Component Boundaries**: Map each mockup section/region to its target component file and props/parameters so layout hierarchy stays 1:1.

## 2. Pre-Gate Visual Parity Checklist

Every item below MUST pass before running `dfs-cli run <target>` on a UI milestone:
- [ ] **Color & Token Fidelity**: Exact hex colors, surfaces, borders, and opacities match the mockup (no approximate palette guesses).
- [ ] **Proportions, Spacing & Radii**: Container proportions, grid/flex gaps, padding, and corner radii match the extracted values.
- [ ] **Typography Hierarchy & Alignment**: Font sizes, weights, line-heights, text alignment, and truncation/wrapping match.
- [ ] **Interactive & Edge States**: All declared states (`default`, `active`, `empty`, `error`, etc.) are wired and visually consistent.
- [ ] **Scope Integrity**: Zero missing mockup blocks and zero unrequested extra visual elements.

## 3. Platform Verification

- **Web UI**: When `chrome-devtools` MCP is available, inspect the live rendered page, DOM structure, and computed styles (`evaluate`, `screenshot`) against the mockup and reconcile any discrepancies before gating.
- **Native / Mobile UI** (e.g., Compose, Glance, SwiftUI): Perform an explicit code-to-mockup audit of theme tokens, layout modifiers, and component hierarchy; cite the verified constants and file/line locations in milestone evidence.
