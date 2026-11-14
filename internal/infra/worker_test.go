package infra

import (
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
)

// withWorker gives the cluster a worker family with one task running, one that finished
// cleanly and one that failed.
func withWorker(e *fakeECS) {
	arn := func(id string) string { return taskPrefix + id }
	e.jobRunning = []string{arn("w1w1w1w1w1w1")}
	e.jobStopped = []string{arn("w2w2w2w2w2w2"), arn("w3w3w3w3w3w3")}
	td := aws.String("arn:aws:ecs:eu-west-1:123:task-definition/scraper:7")
	e.tasks = append(e.tasks,
		ecstypes.Task{TaskArn: aws.String(arn("w1w1w1w1w1w1")), Group: aws.String("family:scraper"), TaskDefinitionArn: td,
			LastStatus: aws.String("RUNNING"), StartedAt: ago(120)},
		ecstypes.Task{TaskArn: aws.String(arn("w2w2w2w2w2w2")), Group: aws.String("family:scraper"), TaskDefinitionArn: td,
			LastStatus: aws.String("STOPPED"), StartedAt: ago(900), StoppedAt: ago(600),
			StoppedReason: aws.String("Essential container in task exited"),
			Containers:    []ecstypes.Container{{ExitCode: aws.Int32(0)}}},
		ecstypes.Task{TaskArn: aws.String(arn("w3w3w3w3w3w3")), Group: aws.String("family:scraper"), TaskDefinitionArn: td,
			LastStatus: aws.String("STOPPED"), StartedAt: ago(800), StoppedAt: ago(700),
			StoppedReason: aws.String("Essential container in task exited"),
			Containers:    []ecstypes.Container{{ExitCode: aws.Int32(1)}}},
	)
}

// A worker started as one-off tasks gets its own panel under the service's tasks, and a
// failed run flags the pane.
func TestWorkerPanel(t *testing.T) {
	e, r, c := healthy()
	withWorker(e)
	p := newPane(e, r, c)
	p.worker = "scraper"
	if err := p.Refresh(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.families, []string{"scraper", "scraper"}) {
		t.Errorf("worker tasks listed by family %v", e.families)
	}
	b := draw(p)
	for _, s := range []string{"Worker scraper", "1 running · 1 ok · 1 failed", "w1w1w1w1", "exit 1", "took 5m"} {
		find(t, b, s)
	}
	// The service's own tasks are still listed, and no worker task among them.
	_, svcY := find(t, b, "aaaaaaaa")
	if _, y := find(t, b, "w1w1w1w1"); y <= svcY {
		t.Errorf("worker task drawn above the service's tasks")
	}
	if s := p.Status(); s.State != "error" || !strings.Contains(s.Msg, "scraper 1 failed") {
		t.Errorf("status %+v", s)
	}
}

// While the worker runs cleanly the pane is busy, not broken.
func TestRunningWorkerIsWorking(t *testing.T) {
	e, r, c := healthy()
	withWorker(e)
	e.jobStopped = e.jobStopped[:1] // only the clean run
	p := newPane(e, r, c)
	p.worker = "scraper"
	if err := p.Refresh(); err != nil {
		t.Fatal(err)
	}
	if s := p.Status(); s.State != "working" || !strings.Contains(s.Msg, "scraper 1 running") {
		t.Errorf("status %+v", s)
	}
}

// An idle worker says so and leaves the pane idle.
func TestIdleWorker(t *testing.T) {
	e, r, c := healthy()
	p := newPane(e, r, c)
	p.worker = "scraper"
	if err := p.Refresh(); err != nil {
		t.Fatal(err)
	}
	find(t, draw(p), "No runs in the last hour")
	if s := p.Status(); s.State != "idle" || strings.Contains(s.Msg, "scraper") {
		t.Errorf("status %+v", s)
	}
}

// Without a worker nothing extra is asked or drawn.
func TestNoWorker(t *testing.T) {
	e, r, c := healthy()
	withWorker(e)
	p := newPane(e, r, c)
	if err := p.Refresh(); err != nil {
		t.Fatal(err)
	}
	if len(e.families) != 0 {
		t.Errorf("asked for families %v", e.families)
	}
	if strings.Contains(draw(p).Text(), "Worker") {
		t.Error("worker panel drawn")
	}
}

// Jobs groups one-off tasks by family and leaves service tasks out.
func TestJobsGroupsByFamily(t *testing.T) {
	e, _, _ := healthy()
	withWorker(e)
	for i := range e.tasks[:3] {
		e.tasks[i].Group = aws.String("service:app")
	}
	jobs := Jobs("main", e.tasks)
	if len(jobs) != 1 {
		t.Fatalf("jobs %+v", jobs)
	}
	j := jobs[0]
	if j.Cluster != "main" || j.Family != "scraper" || j.Rev != "7" || j.Running != 1 || j.OK != 1 || j.Failed != 1 {
		t.Errorf("job %+v", j)
	}
}

// A run someone stopped by hand is cancelled, not failed: it doesn't flag the pane.
func TestCancelledRunIsNotAFailure(t *testing.T) {
	e, r, c := healthy()
	withWorker(e)
	e.jobRunning = nil
	for i := range e.tasks {
		if aws.ToString(e.tasks[i].TaskArn) == taskPrefix+"w3w3w3w3w3w3" {
			e.tasks[i] = ecstypes.Task{TaskArn: e.tasks[i].TaskArn, Group: aws.String("family:scraper"),
				LastStatus: aws.String("STOPPED"), StoppedAt: ago(700), StopCode: ecstypes.TaskStopCodeUserInitiated,
				StoppedReason: aws.String("trial relaunch")}
		}
	}
	p := newPane(e, r, c)
	p.worker = "scraper"
	if err := p.Refresh(); err != nil {
		t.Fatal(err)
	}
	if j := p.job; j.Failed != 0 || j.Cancelled != 1 || j.OK != 1 {
		t.Errorf("job %+v", j)
	}
	find(t, draw(p), "0 running · 1 ok · 1 cancelled")
	if s := p.Status(); s.State != "idle" {
		t.Errorf("status %+v", s)
	}
}
