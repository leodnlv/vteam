package tui

import (
	"testing"

	xansi "github.com/charmbracelet/x/ansi"
)

func TestProjectLabel(t *testing.T) {
	tests := []struct {
		name    string
		project Project
		want    string
	}{
		{
			name:    "aven project with label and branch",
			project: Project{Name: "my-app", FromAven: true, Label: "vteam", Branch: "main"},
			want:    "my-app (aven) · label vteam · ⎇ main ",
		},
		{
			name:    "directory name when the config did not load",
			project: Project{Name: "my-app", Branch: "main"},
			want:    "my-app (dir) · ⎇ main ",
		},
		{
			name:    "omits label and branch when empty",
			project: Project{Name: "my-app", FromAven: true},
			want:    "my-app (aven) ",
		},
		{
			name:    "omits only the branch when it is empty",
			project: Project{Name: "my-app", FromAven: true, Label: "vteam"},
			want:    "my-app (aven) · label vteam ",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Model{deps: Deps{Project: tt.project}}

			got := xansi.Strip(m.projectLabel())

			if got != tt.want {
				t.Errorf("projectLabel() = %q, want %q", got, tt.want)
			}
		})
	}
}
