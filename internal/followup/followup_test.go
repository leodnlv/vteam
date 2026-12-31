package followup

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/leodnlv/vteam/internal/model"
	"github.com/leodnlv/vteam/internal/platform"
	"github.com/leodnlv/vteam/internal/runstate"
	"github.com/leodnlv/vteam/internal/session"
)

const ask = "vteam:changes-requested"

const deadPID = 999999

type fakePlatform struct {
	platform.Platform
	state            model.PRState
	lookupErr        error
	addErr, writeErr error
	added, posted    []string
	onLookup         func()
	// onWrite runs once a label or comment is on the pull request, while the call has not returned yet.
	onWrite func()
}

func (f *fakePlatform) PullRequest(context.Context, string) (model.PullRequestInfo, error) {
	if f.onLookup != nil {
		f.onLookup()
	}
	return model.PullRequestInfo{State: f.state}, f.lookupErr
}

func (f *fakePlatform) AddLabel(_ context.Context, _ int, label string) error {
	if f.addErr == nil {
		f.added = append(f.added, label)
	}
	if f.onWrite != nil {
		f.onWrite()
	}
	return f.addErr
}

func (f *fakePlatform) PostComment(_ context.Context, _ int, body string) error {
	if f.writeErr == nil {
		f.posted = append(f.posted, body)
	}
	if f.onWrite != nil {
		f.onWrite()
	}
	return f.writeErr
}

func newClaims(t *testing.T) Claims {
	t.Helper()
	state := t.TempDir()
	if err := os.MkdirAll(runstate.LocksDir(state), 0o755); err != nil {
		t.Fatal(err)
	}
	return Claims{State: state, AskLabel: ask, MaxFailures: 3, IsAlive: func(pid int) bool { return pid == os.Getpid() }}
}

func (s Claims) mustSave(t *testing.T, c Claim) {
	t.Helper()
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
}

func openPR(number int, created string, mergeable model.PRMergeability, labels ...string) model.OpenPR {
	return model.OpenPR{ReviewablePR: model.ReviewablePR{Number: number, URL: "u"}, CreatedAt: created, Mergeable: mergeable, Labels: labels}
}

func TestRequests(t *testing.T) {
	fork := openPR(9, "1", "conflicting", ask)
	fork.Fork = true
	var got []int
	for _, r := range Requests([]model.OpenPR{
		openPR(1, "1", "conflicting"), openPR(2, "5", "mergeable", ask), openPR(3, "4", "conflicting", ask, StuckLabel),
		openPR(4, "0", "conflicting", StuckLabel), openPR(5, "0", "unknown"), openPR(6, "0", "conflicting"), fork,
	}, ask) {
		n := r.PR.Number
		if !r.Labelled {
			n = -n
		}
		got = append(got, n)
	}
	if diff := cmp.Diff([]int{3, 2, -6, -1}, got); diff != "" {
		t.Errorf("negative numbers only conflict (-want +got):\n%s", diff)
	}
}

func TestTake(t *testing.T) {
	labelled := Request{PR: openPR(5, "1", "mergeable", ask), Labelled: true}
	conflicting := Request{PR: openPR(5, "1", "conflicting")}
	for name, tt := range map[string]struct {
		prev Claim
		req  Request
		want bool
	}{
		"held by a live run":                                    {Claim{RunID: "r", PID: os.Getpid()}, labelled, false},
		"left by a killed run, asked for again":                 {Claim{RunID: "r", PID: deadPID, Label: ask, Failures: 1}, labelled, true},
		"left by a killed run, only conflicting":                {Claim{RunID: "r", PID: deadPID, Failures: 1}, conflicting, false},
		"given up on but not marked yet, only conflicting":      {Claim{StuckReason: "x"}, conflicting, false},
		"given up on but not marked yet, asked for again":       {Claim{StuckReason: "x"}, labelled, true},
		"released after a failure, only conflicting":            {Claim{Failures: 1}, conflicting, true},
		"held by a session that is gone, asked for again":       {Claim{RunID: "gone", Label: ask}, labelled, true},
		"a recovery that was killed, which is not a killed run": {Claim{PID: deadPID, Label: ask}, conflicting, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newClaims(t)
			tt.prev.Number = 5
			s.mustSave(t, tt.prev)
			c, ok, err := s.Take(tt.req, "coder", "run-2", os.Getpid())
			if err != nil || ok != tt.want {
				t.Fatalf("ok = %t, err = %v", ok, err)
			}
			saved, _ := s.Load(5)
			if !ok {
				if diff := cmp.Diff(tt.prev, saved); diff != "" {
					t.Errorf("changed someone else's claim:\n%s", diff)
				}
				return
			}
			want := Claim{Number: 5, URL: "u", Agent: "coder", RunID: "run-2", PID: os.Getpid(), Label: tt.prev.Label, Failures: tt.prev.Failures}
			if diff := cmp.Diff(want, c); diff != "" || saved != c {
				t.Errorf("claim (-want +got):\n%s\nsaved %+v", diff, saved)
			}
		})
	}
}

func TestRecover(t *testing.T) {
	killed := Claim{Number: 5, URL: "u", Agent: "coder", RunID: "run-1", PID: deadPID, Label: ask}
	killedTwice := killed
	killedTwice.Failures = 2
	for name, tt := range map[string]struct {
		claim    Claim
		platform fakePlatform
		// left is the claim afterwards, nil when it is gone.
		left   *Claim
		added  []string
		posted string
		want   *Recovery
	}{
		"a killed run counts as a failure and gives the label back": {
			claim: killed, left: &Claim{Number: 5, URL: "u", Agent: "coder", Failures: 1}, added: []string{ask}, want: &Recovery{Killed: true},
		},
		"the last allowed kill marks the PR stuck": {
			claim: killedTwice, added: []string{StuckLabel}, posted: "3 run(s) in a row failed", want: &Recovery{Killed: true, GaveUp: true},
		},
		"an abandoned session gives the label back without counting": {
			claim: Claim{Number: 5, URL: "u", Agent: "coder", RunID: "abandoned", Label: ask}, added: []string{ask}, want: &Recovery{},
		},
		"a label owed since the platform was down": {
			claim: Claim{Number: 5, URL: "u", Agent: "coder", Label: ask}, added: []string{ask}, want: &Recovery{},
		},
		"a PR given up on while the platform was down": {
			claim: Claim{Number: 5, URL: "u", Agent: "coder", StuckReason: "Blocker: no key."}, added: []string{StuckLabel}, posted: "Blocker: no key.", want: &Recovery{GaveUp: true},
		},
		"a PR that closed owes nothing": {
			claim: killed, platform: fakePlatform{state: "merged"}, want: &Recovery{Killed: true, Closed: true},
		},
		"a counted failure stays": {
			claim: Claim{Number: 5, URL: "u", Agent: "coder", Failures: 1}, left: &Claim{Number: 5, URL: "u", Agent: "coder", Failures: 1},
		},
		"a platform that is still down leaves the claim as it was": {
			claim: killed, platform: fakePlatform{lookupErr: errors.New("offline")}, left: &killed, want: &Recovery{Killed: true, Err: errors.New("")},
		},
		"a stuck comment that fails is tried again": {
			claim: killedTwice, platform: fakePlatform{writeErr: errors.New("offline")}, added: []string{StuckLabel},
			left: &Claim{Number: 5, URL: "u", Agent: "coder", StuckReason: "3 run(s) in a row failed before they finished. Their logs have the errors."},
			want: &Recovery{Killed: true, GaveUp: true, Err: errors.New("")},
		},
		"a live run keeps its claim": {
			claim: Claim{Number: 5, URL: "u", RunID: "run-1", PID: os.Getpid(), Label: ask}, left: &Claim{Number: 5, URL: "u", RunID: "run-1", PID: os.Getpid(), Label: ask},
		},
		"an open session keeps its claim": {
			claim: Claim{Number: 5, URL: "u", RunID: "open", Label: ask}, left: &Claim{Number: 5, URL: "u", RunID: "open", Label: ask},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newClaims(t)
			for id, status := range map[string]session.Status{"open": session.Open, "abandoned": session.Abandoned} {
				if err := session.Save(s.State, session.Session{RunID: id, Status: status}); err != nil {
					t.Fatal(err)
				}
			}
			s.mustSave(t, tt.claim)
			p := tt.platform
			if p.state == "" {
				p.state = model.PROpen
			}
			got, err := s.Recover(context.Background(), platform.Fixed(&p), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			var want []Recovery
			if tt.want != nil {
				want = []Recovery{*tt.want}
				want[0].Claim = tt.claim
			}
			sameErr := cmp.Comparer(func(a, b error) bool { return (a == nil) == (b == nil) })
			if diff := cmp.Diff(want, got, sameErr); diff != "" {
				t.Errorf("recovery (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.added, p.added, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("labels (-want +got):\n%s", diff)
			}
			if posted := strings.Join(p.posted, "\n"); (tt.posted == "") != (posted == "") || !strings.Contains(posted, tt.posted) {
				t.Errorf("posted %q, want %q in it", posted, tt.posted)
			}
			left, ok := s.Load(5)
			if ok != (tt.left != nil) || (ok && left != *tt.left) {
				t.Errorf("claim left = %+v (%t), want %+v", left, ok, tt.left)
			}
		})
	}
}

func TestRecoverHoldsTheClaimMeanwhile(t *testing.T) {
	s := newClaims(t)
	s.mustSave(t, Claim{Number: 5, URL: "u", RunID: "run-1", PID: deadPID, Label: ask})
	p := &fakePlatform{state: model.PROpen}
	p.onLookup = func() {
		if _, ok, _ := s.Take(Request{PR: openPR(5, "1", "mergeable", ask), Labelled: true}, "coder", "run-2", os.Getpid()); ok {
			t.Error("a run took the claim during its recovery")
		}
	}
	if _, err := s.Recover(context.Background(), platform.Fixed(p), time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestClaimIsHeldUntilThePlatformCallsAreDone(t *testing.T) {
	ctx := context.Background()
	mine := Claim{Number: 5, URL: "u", Agent: "coder", RunID: "run-1", PID: os.Getpid(), Label: ask}
	killed := mine
	killed.PID = deadPID
	killedTwice := killed
	killedTwice.Failures = 2
	recoverAll := func(s Claims, p platform.Platform) error {
		_, err := s.Recover(ctx, platform.Fixed(p), time.Second)
		return err
	}
	for name, tt := range map[string]struct {
		claim         Claim
		end           func(Claims, platform.Platform) error
		added, posted int
	}{
		"release":                      {mine, func(s Claims, p platform.Platform) error { _, err := s.Release(ctx, p, mine, false); return err }, 1, 0},
		"release after a failure":      {mine, func(s Claims, p platform.Platform) error { _, err := s.Release(ctx, p, mine, true); return err }, 1, 0},
		"give up":                      {mine, func(s Claims, p platform.Platform) error { return s.GiveUp(ctx, p, mine, "why") }, 1, 1},
		"recovery that gives it back":  {killed, recoverAll, 1, 0},
		"recovery that gives up on it": {killedTwice, recoverAll, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			s := newClaims(t)
			s.mustSave(t, tt.claim)
			p := &fakePlatform{state: model.PROpen}
			p.onWrite = func() {
				p.onWrite = nil
				if _, ok, err := s.Take(Request{PR: openPR(5, "1", "conflicting", ask), Labelled: true}, "other", "run-2", os.Getpid()); ok || err != nil {
					t.Errorf("another run took the claim: %t, %v", ok, err)
				}
				if got, err := s.Recover(ctx, platform.Fixed(p), time.Second); len(got) != 0 || err != nil {
					t.Errorf("another sweep recovered the claim: %+v, %v", got, err)
				}
			}
			if err := tt.end(s, p); err != nil {
				t.Fatal(err)
			}
			if len(p.added) != tt.added || len(p.posted) != tt.posted {
				t.Errorf("added %q, posted %q", p.added, p.posted)
			}
			if c, ok := s.Load(5); ok && (c.PID != 0 || c.RunID != "") {
				t.Errorf("still held: %+v", c)
			}
		})
	}
}

func TestRecoverStopsBetweenClaims(t *testing.T) {
	s := newClaims(t)
	for _, n := range []int{5, 12} {
		s.mustSave(t, Claim{Number: n, URL: "u", RunID: "run-1", PID: deadPID, Label: ask})
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &fakePlatform{state: model.PROpen, onLookup: cancel}
	got, err := s.Recover(ctx, platform.Fixed(p), time.Second)
	if !errors.Is(err, context.Canceled) || len(got) != 1 || got[0].Number != 5 || got[0].Err != nil {
		t.Errorf("recovered %+v err %v", got, err)
	}
}

func TestIsStuckComment(t *testing.T) {
	s, p := newClaims(t), &fakePlatform{}
	if err := s.GiveUp(context.Background(), p, Claim{Number: 5, Agent: "coder"}, "why"); err != nil {
		t.Fatal(err)
	}
	if !IsStuckComment(p.posted[0]) || IsStuckComment("> "+p.posted[0]) || IsStuckComment("🤖 **vteam coder:** fixed") {
		t.Errorf("posted = %q", p.posted[0])
	}
}
