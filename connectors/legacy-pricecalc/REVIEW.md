# Review: legacy-pricecalc

Translated from `cobol/PRICECALC.cbl` (cobol). Nothing deploys this module: a person reviews it, then builds and ships it like any connector.

**Translated by the advisor (Claude).** Read `PricecalcProgram.java` line by line against the original logic at its end: arithmetic (scales, rounding, truncation), conditions, and what happens on bad input.

## What the translation could not follow

- COBOL ROUNDED rounds half away from zero: HALF_UP matches it for positive totals only; check refunds

## Checklist

- [ ] The logic matches the program, including edge cases (zero, negative, maximum values, empty text).
- [ ] The tests pass, and cases taken from production records (inputs and the program's outputs) are added.
- [ ] Add `include("legacy-pricecalc")` to connectors/settings.gradle.kts, run `gradle :legacy-pricecalc:build`, and write its manifest (see examples/connectors/mainframe.yaml) before a connection uses it.
