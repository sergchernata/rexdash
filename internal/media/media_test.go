package media

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	logtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"

	"rexdash/internal/ui"
)

// Lines as media_worker logs them in production.
const (
	stopLine = `16:49:49.453 [info] media_worker job stop job_id=155149 duration_ms=3035 media_duration_ms=25200 video_mode=copy base_name="videos/1/18/19/df63_original"`
	txLine   = `16:49:47.589 [info] media_worker transcribe stop job_id=155150 duration_ms=528 deepgram_request_ms=474 transcript_length=0 utterance_count=0 word_count=0 language="unknown" finalize_job_id=155151`
	failLine = `09:12:01.002 [error] media_worker job exception job_id=155100 duration_ms=2700000 input_key="uploads/a b.mov" kind=:exit reason={:timeout, "ffmpeg encode took longer than 45m"}`
)

func TestParseLine(t *testing.T) {
	j, ok := ParseLine(100, stopLine)
	if !ok || j.ID != "155149" || j.Kind != "job" || j.Failed || j.TookMs != 3035 || j.MediaMs != 25200 || j.Mode != "copy" || j.Name != "videos/1/18/19/df63_original" {
		t.Fatalf("stop: %+v", j)
	}
	if v, ok := j.Speed(); !ok || v < 8.2 || v > 8.4 {
		t.Fatalf("speed %v", v)
	}
	j, ok = ParseLine(100, txLine)
	if !ok || j.Kind != "transcribe" || !j.HasWords || j.Words != 0 {
		t.Fatalf("transcribe: %+v", j)
	}
	j, ok = ParseLine(100, failLine)
	if !ok || !j.Failed || j.Name != "uploads/a b.mov" || j.Reason != `{:timeout, "ffmpeg encode took longer than 45m"}` {
		t.Fatalf("exception: %+v", j)
	}
	if _, ok := j.Speed(); ok {
		t.Fatal("a failure has no speed")
	}
	if _, ok := ParseLine(0, "media_worker booting (node=x)"); ok {
		t.Fatal("not a job line")
	}
}

func TestSummarize(t *testing.T) {
	jobs := []Job{
		{At: 100, Kind: "job", TookMs: 1000, MediaMs: 10000, Mode: "copy"},
		{At: 100, Kind: "job", TookMs: 4000, MediaMs: 8000, Mode: "encode"},
		{At: 100, Kind: "job", TookMs: 9000, MediaMs: 9000, Mode: "encode"},
		{At: 100, Kind: "job", Failed: true},
		{At: 100, Kind: "transcribe", HasWords: true, Words: 0},
		{At: 100, Kind: "transcribe", HasWords: true, Words: 40},
		{At: 10, Kind: "job", TookMs: 99999}, // before the window
	}
	s := Summarize(jobs, 50)
	if s.Done != 3 || s.Failed != 1 || s.Copied != 1 || s.MedianMs != 4000 || s.P95Ms != 9000 {
		t.Fatalf("%+v", s)
	}
	if !s.HasSpeed || s.Speed != 2 { // speeds 10, 2, 1 → median 2
		t.Fatalf("speed %+v", s)
	}
	if s.Transcribed != 2 || s.Silent != 1 {
		t.Fatalf("transcribes %+v", s)
	}
	if z := Summarize(nil, 0); z.Done != 0 || z.HasSpeed || z.MedianMs != 0 {
		t.Fatalf("empty %+v", z)
	}
}

func minutes(from int64, vals ...[2]float64) []Point {
	var out []Point
	for i, v := range vals {
		out = append(out, Point{At: from + int64(i)*60, Waiting: v[0], Active: v[1]})
	}
	return out
}

func repeat(n int, v [2]float64) [][2]float64 {
	out := make([][2]float64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func TestDiagnose(t *testing.T) {
	const now = 100000
	// 25 minutes with 2 waiting, ending now: no worker has picked them up.
	pts := minutes(now-24*60, repeat(25, [2]float64{2, 2})...)
	got := Diagnose(now, pts, now-60, 0, 0)
	if len(got) != 1 || !got[0].Bad || !strings.Contains(got[0].Msg, "2 waiting for 24m") || !strings.Contains(got[0].Msg, "no workers running") {
		t.Fatalf("waiting: %+v", got)
	}
	// 12 minutes waiting is a warning, not yet bad.
	got = Diagnose(now, minutes(now-12*60, repeat(13, [2]float64{1, 1})...), now, 0, 1)
	if len(got) != 1 || got[0].Bad || !strings.Contains(got[0].Msg, "no free worker") {
		t.Fatalf("short wait: %+v", got)
	}
	// One job running for 50 minutes with nothing finishing: past the encode timeout.
	got = Diagnose(now, minutes(now-50*60, repeat(51, [2]float64{0, 1})...), now-3*3600, 0, 1)
	if len(got) != 1 || !got[0].Bad || !strings.Contains(got[0].Msg, "encode timeout") {
		t.Fatalf("running: %+v", got)
	}
	// Running as long, but jobs keep finishing: a busy queue, not a stuck one.
	if got = Diagnose(now, minutes(now-50*60, repeat(51, [2]float64{0, 1})...), now-120, 0, 1); len(got) != 0 {
		t.Fatalf("busy: %+v", got)
	}
	// Figures stopped 10 minutes ago, plus re-queue problems: the bad one first.
	got = Diagnose(now, minutes(now-600, [2]float64{0, 0}), now, 2, 1)
	if len(got) != 2 || !got[0].Bad || !strings.Contains(got[0].Msg, "re-queue") || !strings.Contains(got[1].Msg, "stopped 10m") {
		t.Fatalf("stale: %+v", got)
	}
	// A gap of more than 3 minutes breaks a run.
	gappy := append(minutes(now-40*60, repeat(5, [2]float64{1, 1})...), minutes(now-5*60, repeat(6, [2]float64{1, 1})...)...)
	if got = Diagnose(now, gappy, now, 0, 1); len(got) != 0 {
		t.Fatalf("gap: %+v", got)
	}
	if got = Diagnose(now, nil, 0, 0, 1); len(got) != 1 || got[0].Bad {
		t.Fatalf("no data: %+v", got)
	}
}

func TestMerge(t *testing.T) {
	t0 := time.Unix(1000, 0)
	t1 := t0.Add(time.Minute)
	got := Merge([]time.Time{t1, t0}, []float64{3, 1}, []time.Time{t0}, []float64{4})
	if len(got) != 2 || got[0] != (Point{1000, 1, 4}) || got[1] != (Point{1060, 3, 3}) {
		t.Fatalf("%+v", got)
	}
}

func TestRows(t *testing.T) {
	row := func(ts, msg string) []logtypes.ResultField {
		return []logtypes.ResultField{{Field: aws.String("@timestamp"), Value: aws.String(ts)}, {Field: aws.String("@message"), Value: aws.String(msg)}, {Field: aws.String("@ptr"), Value: aws.String("x")}}
	}
	got := Rows([][]logtypes.ResultField{
		row("2026-12-17 16:49:47.589", txLine),
		row("2026-12-17 16:49:49.453", stopLine),
		row("2026-12-17 16:50:00.000", "unrelated"),
	})
	if len(got) != 2 || got[0].ID != "155149" || got[0].At != time.Date(2026, 12, 17, 16, 49, 49, 0, time.UTC).Unix() {
		t.Fatalf("%+v", got)
	}
}

type fakeECS struct{ spot, ondemand int }

func (f fakeECS) DescribeServices(context.Context, *ecs.DescribeServicesInput, ...func(*ecs.Options)) (*ecs.DescribeServicesOutput, error) {
	n := int32(f.spot + f.ondemand)
	return &ecs.DescribeServicesOutput{Services: []ecstypes.Service{{RunningCount: n, DesiredCount: n, TaskDefinition: aws.String("arn:task-definition/media-worker-production:14")}}}, nil
}

func (f fakeECS) ListTasks(context.Context, *ecs.ListTasksInput, ...func(*ecs.Options)) (*ecs.ListTasksOutput, error) {
	var arns []string
	for range f.spot + f.ondemand {
		arns = append(arns, "arn:task/flow/abc")
	}
	return &ecs.ListTasksOutput{TaskArns: arns}, nil
}

func (f fakeECS) DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	var ts []ecstypes.Task
	for i := range f.spot + f.ondemand {
		cp := "FARGATE"
		if i < f.spot {
			cp = "FARGATE_SPOT"
		}
		ts = append(ts, ecstypes.Task{TaskArn: aws.String("arn:task/flow/t" + string(rune('a'+i))), CapacityProviderName: aws.String(cp), StartedAt: aws.Time(time.Now())})
	}
	return &ecs.DescribeTasksOutput{Tasks: ts}, nil
}

type fakeCW struct{ waiting, active float64 }

func (f fakeCW) GetMetricData(context.Context, *cloudwatch.GetMetricDataInput, ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	now := time.Now()
	res := func(id string, v float64) cwtypes.MetricDataResult {
		return cwtypes.MetricDataResult{Id: aws.String(id), Timestamps: []time.Time{now.Add(-time.Minute)}, Values: []float64{v}}
	}
	return &cloudwatch.GetMetricDataOutput{MetricDataResults: []cwtypes.MetricDataResult{
		res("cpu", 40), res("mem", 20), res("waiting", f.waiting), res("active", f.active),
	}}, nil
}

func (f fakeCW) DescribeAlarms(context.Context, *cloudwatch.DescribeAlarmsInput, ...func(*cloudwatch.Options)) (*cloudwatch.DescribeAlarmsOutput, error) {
	return &cloudwatch.DescribeAlarmsOutput{MetricAlarms: []cwtypes.MetricAlarm{
		{AlarmName: aws.String("media-worker-production-scale-out"), StateValue: cwtypes.StateValueAlarm},
	}}, nil
}

type fakeLogs struct {
	polls   int
	queries []string
}

func (f *fakeLogs) StartQuery(_ context.Context, in *cloudwatchlogs.StartQueryInput, _ ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.StartQueryOutput, error) {
	f.queries = append(f.queries, aws.ToString(in.QueryString))
	return &cloudwatchlogs.StartQueryOutput{QueryId: aws.String("q")}, nil
}

func (f *fakeLogs) GetQueryResults(context.Context, *cloudwatchlogs.GetQueryResultsInput, ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.GetQueryResultsOutput, error) {
	f.polls++
	if f.polls == 1 {
		return &cloudwatchlogs.GetQueryResultsOutput{Status: logtypes.QueryStatusRunning}, nil
	}
	ts := time.Now().UTC().Add(-time.Hour).Format("2006-01-02 15:04:05.000")
	row := func(msg string) []logtypes.ResultField {
		return []logtypes.ResultField{{Field: aws.String("@timestamp"), Value: aws.String(ts)}, {Field: aws.String("@message"), Value: aws.String(msg)}}
	}
	return &cloudwatchlogs.GetQueryResultsOutput{Status: logtypes.QueryStatusComplete, Results: [][]logtypes.ResultField{row(stopLine), row(txLine), row(failLine)}}, nil
}

func TestPaneShowsFleetQueueAndJobs(t *testing.T) {
	logs := &fakeLogs{}
	p := &Media{
		env: "production", cluster: "flow", service: "media-worker-production", group: "media-worker", region: "us-east-1",
		ecs: fakeECS{spot: 2, ondemand: 1}, cw: fakeCW{waiting: 1, active: 3}, logs: logs,
		jobsEvery: time.Hour, st: ui.NewTableState(),
	}
	if err := p.Refresh(); err != nil {
		t.Fatal(err)
	}
	if len(logs.queries) != 1 || !strings.Contains(logs.queries[0], `/^production\//`) {
		t.Fatalf("query %q", logs.queries)
	}
	// Logs are read again only after jobsEvery.
	if err := p.Refresh(); err != nil || len(logs.queries) != 1 {
		t.Fatalf("re-queried logs: %v %d", err, len(logs.queries))
	}
	st := p.Status()
	if st.State != "error" || !strings.Contains(st.Msg, "3 workers · 1 waiting · 2 running · 1 done 24h · 1 failed") {
		t.Fatalf("status %+v", st)
	}
	b := ui.NewBuffer(140, 30)
	p.Draw(b, ui.Rect{W: 140, H: 30})
	text := b.Text()
	for _, want := range []string{"3/3 workers", "2 spot · 1 on-demand · scaling out · rev 14", "1 waiting · 2/9 busy", "Throughput", "8.3×", "1 silent", "Recent videos", "155149", "8.3×", "ffmpeg encode took longer"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

func TestPaneWithNoJobs(t *testing.T) {
	p := &Media{env: "staging", cluster: "flow", service: "media-worker-staging", st: ui.NewTableState()}
	b := ui.NewBuffer(100, 24)
	p.Draw(b, ui.Rect{W: 100, H: 24})
	if !strings.Contains(b.Text(), "Loading jobs") || p.Status().State != "working" {
		t.Fatalf("%s", b.Text())
	}
}
