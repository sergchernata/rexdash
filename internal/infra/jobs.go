package infra

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
)

// Job is a task family run as one-off tasks rather than as a service, like a worker that
// another app starts once per batch. ECS lists stopped tasks for about an hour, so OK and
// Failed cover roughly the last hour.
type Job struct {
	Cluster, Family string
	Rev             string // the newest task definition revision seen
	Running         int
	OK, Failed      int
	Cancelled       int // stopped by hand
	tasks           []task
}

// Summary is "2 running · 5 ok · 1 failed", leaving out the zero counts after running.
func (j Job) Summary() string {
	s := fmt.Sprintf("%d running", j.Running)
	if j.OK > 0 {
		s += fmt.Sprintf(" · %d ok", j.OK)
	}
	if j.Failed > 0 {
		s += fmt.Sprintf(" · %d failed", j.Failed)
	}
	if j.Cancelled > 0 {
		s += fmt.Sprintf(" · %d cancelled", j.Cancelled)
	}
	return s
}

// TaskAPI is what listing and describing tasks needs.
type TaskAPI interface {
	ListTasks(context.Context, *ecs.ListTasksInput, ...func(*ecs.Options)) (*ecs.ListTasksOutput, error)
	DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error)
}

// ListTasks describes a cluster's running and recently stopped tasks: those of one family,
// or all of them when family is "".
func ListTasks(ctx context.Context, api TaskAPI, cluster, family string) ([]ecstypes.Task, error) {
	var arns []string
	for _, status := range []ecstypes.DesiredStatus{ecstypes.DesiredStatusRunning, ecstypes.DesiredStatusStopped} {
		in := &ecs.ListTasksInput{Cluster: &cluster, DesiredStatus: status}
		if family != "" {
			in.Family = &family
		}
		p := ecs.NewListTasksPaginator(api, in)
		for p.HasMorePages() {
			r, err := p.NextPage(ctx)
			if err != nil {
				return nil, Err(err)
			}
			arns = append(arns, r.TaskArns...)
		}
	}
	return describeTasks(ctx, api, cluster, arns)
}

// describeTasks describes tasks in batches of 100, the most DescribeTasks takes.
func describeTasks(ctx context.Context, api TaskAPI, cluster string, arns []string) ([]ecstypes.Task, error) {
	var out []ecstypes.Task
	for i := 0; i < len(arns); i += 100 {
		r, err := api.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: &cluster, Tasks: arns[i:min(i+100, len(arns))]})
		if err != nil {
			return nil, Err(err)
		}
		out = append(out, r.Tasks...)
	}
	return out, nil
}

// Jobs groups a cluster's one-off tasks by family, leaving out tasks that belong to a service.
func Jobs(cluster string, ts []ecstypes.Task) []Job {
	byFamily := map[string]*Job{}
	var revAt = map[string]int64{}
	for _, t := range ts {
		family, ok := strings.CutPrefix(aws.ToString(t.Group), "family:")
		if !ok {
			continue
		}
		j := byFamily[family]
		if j == nil {
			j = &Job{Cluster: cluster, Family: family}
			byFamily[family] = j
		}
		x := toTask(t)
		switch {
		case !x.finished():
			j.Running++
		case x.ok:
			j.OK++
		case x.cancelled:
			j.Cancelled++
		default:
			j.Failed++
		}
		if td := aws.ToString(t.TaskDefinitionArn); td != "" && x.started >= revAt[family] {
			j.Rev, revAt[family] = td[strings.LastIndex(td, ":")+1:], x.started
		}
		j.tasks = append(j.tasks, x)
	}
	var out []Job
	for _, j := range byFamily {
		sortTasks(j.tasks)
		out = append(out, *j)
	}
	slices.SortFunc(out, func(a, b Job) int { return cmp.Compare(a.Family, b.Family) })
	return out
}

// toTask reads what the panes show of a task.
func toTask(t ecstypes.Task) task {
	var exit, reason string
	clean := false
	if len(t.Containers) > 0 {
		c := t.Containers[0]
		if c.ExitCode != nil {
			exit = fmt.Sprintf("exit %d ", *c.ExitCode)
			clean = *c.ExitCode == 0
		}
		reason = aws.ToString(c.Reason)
	}
	if t.StoppedReason != nil {
		reason = *t.StoppedReason
	}
	arn := aws.ToString(t.TaskArn)
	id := arn[strings.LastIndex(arn, "/")+1:]
	if r := []rune(id); len(r) > 8 {
		id = string(r[:8])
	}
	return task{
		id:      id,
		status:  aws.ToString(t.LastStatus),
		health:  string(t.HealthStatus),
		started: Secs(t.StartedAt),
		stopped: Secs(t.StoppedAt),
		reason:  strings.TrimSpace(exit + reason),
		ok:      clean,
		// Someone stopped it (StopTask, or the console) rather than it failing.
		cancelled: t.StopCode == ecstypes.TaskStopCodeUserInitiated,
	}
}

// sortTasks puts running tasks first, then newest first.
func sortTasks(ts []task) {
	slices.SortStableFunc(ts, func(a, b task) int {
		ar, br := !a.finished(), !b.finished()
		if ar != br {
			if ar {
				return -1
			}
			return 1
		}
		return int(b.started - a.started)
	})
}
