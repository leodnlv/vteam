# Installing vteam's skills

The skills in this directory are embedded in the `vteam` binary. Install them as user-scoped skills so they work from any project:

```bash
vteam skill install          # Claude Code: ~/.claude/skills/
vteam skill install --pi     # pi: ~/.pi/agent/skills/, or $PI_CODING_AGENT_DIR/skills/
```

The skills are copied as plain files, so you can commit them with the rest of your configuration (include the `.vteam-skill` files). Run the command again after upgrading vteam.

## Verify

From any project, type `/<skill-name>` in Claude Code (e.g. `/create-vteam-agent`), or `/skill:<skill-name>` in pi.

## Editing a skill

Edit it here, not in the installed copy, then install it from this checkout:

```bash
just dev skill install
```

vteam keeps installed copies that were edited by hand. Pass `--force` to overwrite them.

## Adding a skill

Create `skills/<name>/SKILL.md`. It is embedded on the next build. Add the name to `TestEmbeddedSkills` in `internal/skill/skill_test.go`.

## Removing the skills

```bash
vteam skill uninstall        # add --pi for pi
```
