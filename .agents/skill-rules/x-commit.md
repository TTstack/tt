# Order and verify tt commit units

Order dependent units so each intermediate commit builds and passes its
applicable checks. Combine inseparable changes that establish one behavior.
Use the [atomic commit procedure](../../docs/ai-workflow.md#atomic-local-commits)
to verify the candidate independently of other working changes, then check
the final aggregate against the pinned parity contract.
