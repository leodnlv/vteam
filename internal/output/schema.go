package output

import (
	"encoding/json"
)

type SchemaOptions struct {
	TaskContent bool
	// ReviewContent offers only the code review content and leaves out the commit fields, for input: review agents.
	ReviewContent bool
	// Approve adds the required approve verdict to the review content, for review agents with approve: true.
	Approve       bool
	Memory        bool
	ThreadReplies bool
}

func stringSchema(minLength int) map[string]any {
	s := map[string]any{"type": "string"}
	if minLength > 0 {
		s["minLength"] = minLength
	}
	return s
}

func strictObject(properties map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}

func stringArray(minItems int) map[string]any {
	s := map[string]any{"type": "array", "items": stringSchema(0)}
	if minItems > 0 {
		s["minItems"] = minItems
	}
	return s
}

// Schema is the JSON Schema passed to `claude --json-schema`. It mirrors validate and offers the same optional
// fields as the prompt's output instructions, so Claude Code rejects a final answer that Parse would reject.
func Schema(o SchemaOptions) string {
	content := strictObject(map[string]any{
		"type": map[string]any{"type": "string", "enum": []string{"generic"}},
		"body": stringSchema(0),
	}, "type", "body")
	if o.TaskContent {
		content = strictObject(map[string]any{
			"type": map[string]any{"type": "string", "enum": []string{"task"}},
			"body": strictObject(map[string]any{
				"title":        stringSchema(1),
				"severity":     map[string]any{"type": "string", "enum": []string{"critical", "high", "medium", "low"}},
				"description":  stringSchema(1),
				"suggestedFix": stringSchema(0),
				"files":        stringArray(1),
			}, "title", "severity", "description", "files"),
		}, "type", "body")
	}

	if o.ReviewContent {
		body := map[string]any{
			"comments": map[string]any{
				"type": "array",
				"items": strictObject(map[string]any{
					"path": stringSchema(1),
					"line": map[string]any{"type": "integer", "minimum": 1},
					"body": stringSchema(1),
				}, "path", "line", "body"),
			},
		}
		required := []string{"comments"}
		if o.Approve {
			body["approve"] = map[string]any{"type": "boolean"}
			required = append(required, "approve")
		}
		content = strictObject(map[string]any{
			"type": map[string]any{"type": "string", "enum": []string{"review"}},
			"body": strictObject(body, required...),
		}, "type", "body")
	}

	properties := map[string]any{
		"status":        map[string]any{"type": "string", "enum": []string{"completed", "partial", "blocked", "failed"}},
		"summary":       stringSchema(0),
		"content":       content,
		"blockerReason": stringSchema(0),
	}
	if !o.ReviewContent {
		properties["filesChanged"] = stringArray(0)
		properties["commitMessage"] = strictObject(map[string]any{"subject": stringSchema(1), "body": stringSchema(0)}, "subject", "body")
	}
	if o.Memory {
		properties["memoryUpdate"] = stringSchema(0)
		properties["memoryFacts"] = stringArray(0)
	}
	if o.ThreadReplies {
		properties["threadReplies"] = map[string]any{
			"type":  "array",
			"items": strictObject(map[string]any{"thread": stringSchema(1), "body": stringSchema(1)}, "thread", "body"),
		}
	}

	data, err := json.Marshal(strictObject(properties, "status", "summary"))
	if err != nil {
		panic(err)
	}
	return string(data)
}
