# internal/output

The contract between Claude and the orchestrator: `model.AgentOutput`.

These describe the same shape and must change together:

- `model.AgentOutput` and `Content` in `internal/model`
- `validate` in `output.go`
- `Schema` in `schema.go`, passed to `claude --json-schema`
- the instructions Claude reads: `fields.go` and `review.go` in `internal/prompt`, pinned byte for byte in `testdata/golden/`
- `skills/create-vteam-agent/SKILL.md`

`contract_test.go` compares the schema with the validator, but not with the prompt text.

- The schema is stricter than the validator: the validator ignores unknown keys, because output can also arrive as plain text without `structured_output`. `null` is always rejected.
- `memoryUpdate`, `memoryFacts`, and `threadReplies` are offered only when the run can use them.
- `tasks` content (a list of findings) is accepted only from interactive sessions, through `ParseInteractive`.
- Review threads are labelled `T1`, `T2`, … in the prompt, so Claude never handles platform IDs.
