package cron

import (
	"errors"
	"testing"
	"time"
)

func TestCompletionRespectsJobLifetime(t *testing.T) {
	for _, op := range []string{"pause", "pause_failure", "resume", "replace", "once"} {
		t.Run(op, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			e := NewEngine()
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var schedule Schedule = IntervalSchedule{Interval: time.Hour}
			if op == "once" {
				schedule = OnceSchedule{At: time.Now().Add(time.Hour)}
			}
			must(e.AddJob("job", "original", "", schedule, func() error {
				close(started)
				<-release
				if op == "pause_failure" {
					return errors.New("test failure")
				}
				return nil
			}))
			if op == "once" {
				must(e.SetDeleteAfterRun("job", true))
			}
			now := time.Now().Add(2 * time.Hour)
			go func() { defer close(done); e.tick(now) }()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("job did not run")
			}
			must(e.PauseJob("job"))
			if op == "replace" {
				must(e.RemoveJob("job"))
				must(e.AddJob("job", "new", "", schedule, func() error { t.Error("replacement executed"); return nil }))
			}
			if op == "resume" {
				must(e.ResumeJob("job"))
			}
			before, _ := e.GetJob("job")
			close(release)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("job did not stop")
			}
			after, ok := e.GetJob("job")
			if !ok {
				t.Fatal("job removed")
			}
			if op == "replace" {
				if after.RunCount != 0 || len(after.RunHistory) != 0 || !after.NextRun.Equal(before.NextRun) || !after.LastRun.IsZero() {
					t.Fatalf("replacement inherited history: %+v", after)
				}
				return
			}
			if after.RunCount != 1 || len(after.RunHistory) != 1 {
				t.Fatalf("lost history: %+v", after)
			}
			if op == "resume" {
				if after.Status != StatusIdle || !after.NextRun.Equal(before.NextRun) {
					t.Fatalf("resume schedule overwritten: %+v", after)
				}
				return
			}
			if after.Status != StatusPaused {
				t.Errorf("pause overwritten: %v", after.Status)
			}
			if op == "pause_failure" && (after.ErrorCount != 1 || after.RunHistory[0].Status != "error") {
				t.Error("failed execution not recorded")
			}
			if after.Status == StatusPaused {
				e.tick(now.Add(time.Hour))
			}
		})
	}
}
