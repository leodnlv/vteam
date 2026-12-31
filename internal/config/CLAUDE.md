# internal/config

Fields and rules: [`agent.json`](https://vteam.leodnlv.com/configuration/agent/), [`vteam.config.json`](https://vteam.leodnlv.com/configuration/project/).

## Changing an `agent.json` field

1. The validator and its cross-field rules in `agent.go`.
2. `agent.schema.json`, maintained by hand, and its identical copy `vteam/agent.schema.json`. A test compares the keys and the copies. The schema does not express the cross-field rules.
3. `testdata/golden/agent-config.json`, which pins every message.
4. `docs/src/content/docs/configuration/agent.mdx`.
5. `skills/create-vteam-agent/SKILL.md` and `skills/vteam/SKILL.md`.
6. The TUI's Info tab, if the field should show there.

A removed field stays a load error that says what to use instead (`removedAgentRules`).

- `agent.json` rejects unknown keys at every level. `vteam.config.json` ignores them, except inside `identities`.
- Whether an `identity` exists is checked when a run starts, not on load.
- `write.go` keeps the key order of the files it edits.
