// Package skills embeds vteam's agent skills, one directory with a SKILL.md per skill.
package skills

import "embed"

//go:embed *
var FS embed.FS
