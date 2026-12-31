package run

import (
	"errors"
	"fmt"

	"github.com/leodnlv/vteam/internal/claude"
	"github.com/leodnlv/vteam/internal/memory"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/output"
	"github.com/leodnlv/vteam/internal/prompt"
)

func (r *runner) readMemory() (facts, log string) {
	if r.agent.Memory == nil {
		return "", ""
	}
	return memory.ReadFacts(r.State, r.agent.Name), memory.ReadLog(r.State, r.agent.Name)
}

// buildPrompt takes the command that submits an interactive session's output, "" for a headless run.
func (r *runner) buildPrompt(submitCommand string) (prompt.Parts, error) {
	idx, err := r.Tasks.GetIndex(r.ctx)
	if err != nil {
		return prompt.Parts{}, err
	}
	facts, recent := r.readMemory()
	about := r.work.context()
	parts, err := prompt.Build(prompt.Input{
		Agent: r.agent, Existing: idx.All, Task: r.task, FollowUp: about.followUp, CodeReview: about.codeReview,
		Focus: r.opts.Focus, MemoryFacts: facts, MemoryLog: recent, SubmitCommand: submitCommand,
	})
	if err != nil {
		return prompt.Parts{}, err
	}
	r.Log.Step("prompt built")
	return parts, nil
}

func (r *runner) runAgent(dir string) (model.AgentOutput, error) {
	parts, err := r.buildPrompt("")
	if err != nil {
		return model.AgentOutput{}, err
	}

	title := "Agent: " + r.agent.Name
	if r.agent.Model != "" {
		title += " (" + r.agent.Model + ")"
	}
	r.Log.Section(title)
	r.state.Status = model.RunClaudeRunning
	r.writeState()

	res, err := r.Claude.Run(r.ctx, claude.Options{
		SystemPrompt: parts.SystemPrompt, UserPrompt: parts.UserPrompt, Dir: dir, Model: r.agent.Model,
		AllowedTools: r.agent.AllowedTools, DisallowedTools: r.agent.DisallowedTools, JSONSchema: parts.OutputSchema,
	})
	r.claudeFailed = err != nil || res.ExitCode != 0
	if err != nil {
		return model.AgentOutput{}, err
	}
	if res.ExitCode != 0 {
		return model.AgentOutput{}, exitError(res)
	}
	answer := res.StructuredOutput
	if answer == "" {
		answer = res.ResultText
	}
	if answer == "" {
		return model.AgentOutput{}, errors.New("claude produced no output")
	}

	r.state.Status = model.RunProcessing
	r.writeState()
	r.Log.Section("Result")
	out, err := output.Parse(answer)
	if err != nil {
		return out, err
	}
	r.memUpdate, r.memFacts = out.MemoryUpdate, out.MemoryFacts
	r.state.ClaudeOutput = &out
	r.state.CommitMessage = out.CommitMessage
	return out, nil
}

func exitError(res claude.Result) error {
	err := fmt.Errorf("claude exited with code %d", res.ExitCode)
	if message := res.FailureMessage(); message != "" {
		err = fmt.Errorf("%w: %s", err, message)
	}
	return err
}

func sectionTitle(name, model string) string {
	if model != "" {
		return name + " (" + model + ")"
	}
	return name
}

// runOnFinishHook reports whether the hook is over: false only when a stop cut it off. A failed hook is over too.
func (r *runner) runOnFinishHook() bool {
	hook := r.agent.OnFinish
	if hook == nil {
		return true
	}
	r.Log.Section(sectionTitle("On-finish hook", hook.Model))
	parts, err := prompt.OnFinish(hook, *r.outcome)
	if err == nil {
		var res claude.Result
		res, err = r.Claude.Run(r.stopCtx, claude.Options{SystemPrompt: parts.SystemPrompt, UserPrompt: parts.UserPrompt, Dir: r.Cwd,
			Model: hook.Model, AllowedTools: hook.AllowedTools, DisallowedTools: hook.DisallowedTools})
		// A claude killed by a stop is a non-zero exit code, not an error.
		if err == nil && res.ExitCode != 0 {
			err = exitError(res)
		}
	}
	if err != nil {
		r.Log.Warn("on-finish hook failed: " + err.Error())
	}
	return err == nil || r.stopCtx.Err() == nil
}
