package tasks

import (
	"regexp"
	"slices"
	"strings"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/model"
)

// ReviewLabel marks an active task whose pull request is open: the work is pushed and waits for review and merge.
const ReviewLabel = "review"

// InReview reports whether t is waiting on its pull request rather than being worked on.
func InReview(t model.Task) bool {
	return t.Status == model.StatusActive && t.Metadata[model.MetaPRURL] != "" && slices.Contains(t.Labels, ReviewLabel)
}

var labelSeparators = regexp.MustCompile(`[^a-z0-9]+`)

// ToAvenLabel mirrors aven's label normalization, so the labels vteam writes match the ones aven stores.
func ToAvenLabel(name string) string {
	return strings.Trim(labelSeparators.ReplaceAllString(strings.ToLower(name), "-"), "-")
}

func AgentLabel(cfg config.Tasks, agent string) string {
	return ToAvenLabel(cfg.Label + "-" + agent)
}

func LabelsOnCreate(cfg config.Tasks, agent string) []string {
	return []string{AgentLabel(cfg, agent)}
}

func LabelsOnDone(cfg config.Tasks, agent string) []string {
	return []string{AgentLabel(cfg, agent)}
}
