package tasks

import (
	"regexp"
	"slices"
	"strings"

	"github.com/leodnlv/vteam/internal/config"
	"github.com/leodnlv/vteam/internal/model"
)

// ReviewLabel shows humans browsing aven which active tasks are in review. vteam adds and removes it, and the merge
// ensurer restores it when it goes missing, but InReview does not depend on it.
const ReviewLabel = "review"

// InReview reports whether t is waiting on its pull request rather than being worked on: it is active, has a PR, and
// no run or interactive session claims it.
func InReview(t model.Task) bool {
	return t.Status == model.StatusActive && t.Metadata[model.MetaPRURL] != "" && t.Metadata[model.MetaClaimedBy] == ""
}

// PRCreationFailed reports whether t was parked because its branch was pushed but its PR could not be created. A
// backlog task with completed finished a run instead: on a branch without a PR, or on a PR whose pr-url was removed.
func PRCreationFailed(t model.Task) bool {
	return t.Status == model.StatusBacklog && t.Metadata[model.MetaBranch] != "" &&
		t.Metadata[model.MetaPRURL] == "" && t.Metadata[model.MetaCompleted] == ""
}

func HasReviewLabel(t model.Task) bool {
	return slices.Contains(t.Labels, ReviewLabel)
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
