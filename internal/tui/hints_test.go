package tui

import (
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func hintDescs(m Model) []string {
	var descs []string
	for _, b := range m.hints() {
		descs = append(descs, b.Help().Desc)
	}
	return descs
}

func TestHintsWhenHelpIsOpen(t *testing.T) {
	m := Model{help: true, tab: TabAgents}

	got := hintDescs(m)

	if diff := cmp.Diff([]string{"scroll", "close help"}, got); diff != "" {
		t.Errorf("hints mismatch (-want +got):\n%s", diff)
	}
}

func TestHintsForDialogs(t *testing.T) {
	tests := []struct {
		name string
		m    Model
		want []string
	}{
		{"menu", Model{dialog: dialog{kind: dialogMenu}}, []string{"move", "choose", "close"}},
		{"stop", Model{dialog: dialog{kind: dialogStop}}, []string{"stop", "choose", "cancel"}},
		{"clean sessions", Model{dialog: dialog{kind: dialogCleanSessions}}, []string{"clean up", "choose", "cancel"}},
		{"task picker", Model{dialog: dialog{kind: dialogRun, runView: runPickTask}}, []string{"choose", "move", "back"}},
		{"focus editor", Model{dialog: dialog{kind: dialogRun, runView: runEditFocus}}, []string{"save", keys.NewLine.Help().Desc, "discard"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if diff := cmp.Diff(tt.want, hintDescs(tt.m)); diff != "" {
				t.Errorf("hints mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestHintsRunSummaryOffersTaskKeyOnlyWhenPickerEnabled(t *testing.T) {
	without := Model{dialog: dialog{kind: dialogRun}}
	with := Model{dialog: dialog{kind: dialogRun, picker: taskPicker{enabled: true}}}
	pick := keys.PickTask.Help().Desc

	if slices.Contains(hintDescs(without), pick) {
		t.Errorf("hints %v offer %q without a task picker", hintDescs(without), pick)
	}
	if !slices.Contains(hintDescs(with), pick) {
		t.Errorf("hints %v lack %q with a task picker", hintDescs(with), pick)
	}
}

func TestHintsAgentsTabSwitchesOnLogFocus(t *testing.T) {
	sidebar := hintDescs(Model{tab: TabAgents})
	logFocus := hintDescs(Model{tab: TabAgents, agents: agentsState{focusLog: true}})

	if !slices.Contains(sidebar, "actions") || slices.Contains(sidebar, "follow") {
		t.Errorf("sidebar hints = %v, want actions and no follow", sidebar)
	}
	if !slices.Contains(logFocus, "follow") || slices.Contains(logFocus, "actions") {
		t.Errorf("log hints = %v, want follow and no actions", logFocus)
	}
	for _, descs := range [][]string{sidebar, logFocus} {
		if !slices.Contains(descs, "wrap") || !slices.Contains(descs, "quit") {
			t.Errorf("hints = %v, want wrap and quit", descs)
		}
	}
}

func TestHintsOverviewHasWindowAndCleanKeysOthersDoNot(t *testing.T) {
	overview := hintDescs(Model{tab: TabOverview})
	info := hintDescs(Model{tab: TabInfo})

	for _, want := range []string{"24h/7d", "clean sessions", "top/bottom", "quit"} {
		if !slices.Contains(overview, want) {
			t.Errorf("overview hints %v lack %q", overview, want)
		}
	}
	for _, unwanted := range []string{"24h/7d", "clean sessions"} {
		if slices.Contains(info, unwanted) {
			t.Errorf("info hints %v include %q", info, unwanted)
		}
	}
}
