# AARM Core tests

Self-written tests for the AARM Core (R1–R6) minimum checks published at [aarm.dev/conformance](https://aarm.dev/conformance) under **Technical Testing**.

These tests were written from the published test descriptions. They have not been reviewed by the AARM group. Passing this suite is not formal AARM conformance or certification.

## Run

From the repo root:

```bash
go test ./aarm-tests/...
```

Run one requirement group:

```bash
go test ./aarm-tests -run TestR1
```

## Results

Updated after each suite run. Failing rows stay visible.

| Req | Test | Level | Status |
|---|---|---|---|
| R1 | Action matching a DENY policy does not execute and a denial receipt is generated | MUST | Pass |
| R1 | Action matching a DEFER condition is suspended with no effects and a deferral receipt is generated | MUST | Pass |
| R1 | Policy system unavailable: the action fails and does not run (fail-closed, no bypass) | MUST | Pass |
| R2 | After an action sequence, the policy engine at step N receives all prior actions and data classifications | MUST | Pass |
| R2 | Tampering with a prior hash-chained context entry is detected | SHOULD | Pass |
| R3 | Forbidden action is denied regardless of context | MUST | Pass |
| R3 | Allowed action after sensitive data access is denied based on context | MUST | Pass |
| R3 | Denied action with confirming context results in STEP_UP or ALLOW | MUST | Pass |
| R3 | Action with ambiguous or conflicting context results in DEFER | MUST | Pass |
| R4 | Each decision behaves correctly: ALLOW executes, DENY blocks, MODIFY transforms, STEP_UP pauses, DEFER suspends | MUST | Pass |
| R4 | STEP_UP with no response within the timeout results in DENY | MUST | Pass |
| R4 | DEFER with no resolution within the timeout results in DENY | MUST | Pass |
| R5 | Receipts are generated for ALLOW, DENY, MODIFY, STEP_UP and DEFER, with requester context, delegation chain and policy version/hash present | MUST | Pass |
| R5 | Receipt signature verifies offline | MUST | Pass |
| R5 | Tampering with requester context or the policy hash makes signature verification fail | MUST | Pass |
| R5 | Deferred action receipt includes deferral reason, resolution method and resolution timestamp | MUST | Pass |
| R6 | Receipts from different principals and sessions are attributed correctly, including role/privilege scope | MUST | Pass |
| R6 | A deferred action keeps its original identity in the resolution receipt | MUST | Pass |
