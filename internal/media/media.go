// Package media is the Media pane: the media_worker video fleet. Workers (ECS tasks, Spot or
// on-demand, CPU and memory), the queue it publishes to CloudWatch (Deelr/MediaWorker), jobs
// that look stuck, and every finished job from the worker's log lines: how long it took and how
// fast that was against the video's own length.
package media

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	logtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/gdamore/tcell/v2"

	"rexdash/internal/awsx"
	"rexdash/internal/infra"
	"rexdash/internal/ui"
)

var (
	FILM  = ui.Ic{Glyph: "", Plain: "▶"}
	QUEUE = ui.Ic{Glyph: "", Plain: "≡"}
	BOLT  = ui.Ic{Glyph: "", Plain: "»"}
)

// The worker's limits (video repo README): an encode times out after 45 minutes, and each
// node runs up to 3 encodes at once.
const (
	encodeTimeout = 45 * 60
	perNode       = 3
	window        = 30 * 86400 // log retention: how far back jobs are read
)

// Job is one finished media or transcribe job, from its log line.
type Job struct {
	At       int64  // when it finished
	ID       string // Oban job id
	Kind     string // "job" (download, encode, upload) or "transcribe"
	Failed   bool
	TookMs   int64
	MediaMs  int64  // the video's length; 0 for transcribes and failures
	Mode     string // copy | encode
	Words    int64  // transcribe: words heard
	Reason   string // failure
	Name     string // the upload's base name
	HasWords bool
}

// Speed is how many seconds of video the job got through per second of work.
func (j Job) Speed() (float64, bool) {
	if j.Failed || j.TookMs <= 0 || j.MediaMs <= 0 {
		return 0, false
	}
	return float64(j.MediaMs) / float64(j.TookMs), true
}

var lineRe = regexp.MustCompile(`media_worker (job|transcribe) (stop|exception) (.*)$`)
var keyRe = regexp.MustCompile(`(?:^| )(\w+)=`)

// fields reads `key=value` pairs; a quoted value is unquoted. reason, the last field of a
// failure, runs to the end of the line, since it can hold spaces.
func fields(s string) map[string]string {
	out := map[string]string{}
	locs := keyRe.FindAllStringSubmatchIndex(s, -1)
	for i, l := range locs {
		key := s[l[2]:l[3]]
		end := len(s)
		if i+1 < len(locs) && key != "reason" {
			end = locs[i+1][0]
		}
		v := strings.TrimSpace(s[l[1]:end])
		if u, err := strconv.Unquote(v); err == nil {
			v = u
		}
		out[key] = v
		if key == "reason" {
			break
		}
	}
	return out
}

// ParseLine reads a TelemetryLogger line (MediaWorker.TelemetryLogger in the video repo).
func ParseLine(at int64, msg string) (Job, bool) {
	m := lineRe.FindStringSubmatch(msg)
	if m == nil {
		return Job{}, false
	}
	f := fields(m[3])
	num := func(k string) int64 { n, _ := strconv.ParseInt(f[k], 10, 64); return n }
	j := Job{
		At: at, ID: f["job_id"], Kind: m[1], Failed: m[2] == "exception",
		TookMs: num("duration_ms"), MediaMs: num("media_duration_ms"), Mode: f["video_mode"],
		Reason: f["reason"], Name: f["base_name"],
	}
	if w, ok := f["word_count"]; ok {
		j.Words, _ = strconv.ParseInt(w, 10, 64)
		j.HasWords = true
	}
	if j.Name == "" {
		j.Name = f["input_key"]
	}
	return j, true
}

// Stats sums up the jobs finished since a moment.
type Stats struct {
	Done, Failed, Copied int
	MedianMs, P95Ms      int64
	Speed                float64 // median, × realtime
	HasSpeed             bool
	Transcribed, Silent  int // transcribes; ones that heard no words
}

func pct(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[int(math.Ceil(p*float64(len(sorted))))-1]
}

func Summarize(jobs []Job, since int64) Stats {
	var s Stats
	var took []int64
	var speeds []float64
	for _, j := range jobs {
		if j.At < since {
			continue
		}
		switch {
		case j.Kind == "transcribe" && !j.Failed:
			s.Transcribed++
			if j.HasWords && j.Words == 0 {
				s.Silent++
			}
		case j.Failed:
			s.Failed++
		default:
			s.Done++
			if j.Mode == "copy" {
				s.Copied++
			}
			took = append(took, j.TookMs)
			if v, ok := j.Speed(); ok {
				speeds = append(speeds, v)
			}
		}
	}
	slices.Sort(took)
	s.MedianMs, s.P95Ms = pct(took, 0.5), pct(took, 0.95)
	if len(speeds) > 0 {
		slices.Sort(speeds)
		s.Speed, s.HasSpeed = speeds[(len(speeds)-1)/2], true
	}
	return s
}

// Point is one minute of the queue: jobs ready and waiting, and waiting plus running.
type Point struct {
	At              int64
	Waiting, Active float64
}

// Issue is something wrong with the fleet, worst first.
type Issue struct {
	Bad bool
	Msg string
}

// trailing is how long the condition has held, back from the newest point, allowing for a
// missed publish or two.
func trailing(pts []Point, cond func(Point) bool) int64 {
	if len(pts) == 0 || !cond(pts[len(pts)-1]) {
		return 0
	}
	start := pts[len(pts)-1].At
	for i := len(pts) - 2; i >= 0 && cond(pts[i]) && start-pts[i].At <= 180; i-- {
		start = pts[i].At
	}
	return pts[len(pts)-1].At - start
}

// Diagnose finds jobs that look stuck: waiting with nobody picking them up, a job running past
// the encode timeout, re-queue failures, or the queue figures going quiet.
func Diagnose(now int64, pts []Point, lastDone int64, requeue float64, workers int) []Issue {
	var out []Issue
	if requeue > 0 {
		out = append(out, Issue{true, fmt.Sprintf("%.0f re-queue problems in 24h: jobs from a stopped worker weren't put back", requeue)})
	}
	if len(pts) == 0 {
		return append(out, Issue{false, "no queue figures in 24h: is the worker publishing?"})
	}
	last := pts[len(pts)-1]
	if age := now - last.At; age > 5*60 {
		out = append(out, Issue{false, fmt.Sprintf("queue figures stopped %s ago: the worker's leader isn't publishing", ui.Dur(age))})
	}
	if w := trailing(pts, func(p Point) bool { return p.Waiting > 0 }); w >= 10*60 {
		why := "no free worker"
		if workers == 0 {
			why = "no workers running"
		}
		out = append(out, Issue{w >= 20*60, fmt.Sprintf("%.0f waiting for %s: %s", last.Waiting, ui.Dur(w), why)})
	}
	busy := trailing(pts, func(p Point) bool { return p.Active-p.Waiting > 0 })
	if busy > encodeTimeout && now-lastDone > encodeTimeout {
		out = append(out, Issue{true, fmt.Sprintf("a job has been running for %s with none finishing: past the %dm encode timeout", ui.Dur(busy), encodeTimeout/60)})
	}
	sort.SliceStable(out, func(i, k int) bool { return out[i].Bad && !out[k].Bad })
	return out
}

// Worker is one running ECS task.
type Worker struct {
	ID      string
	Spot    bool
	Started int64
}

type ecsAPI interface {
	DescribeServices(context.Context, *ecs.DescribeServicesInput, ...func(*ecs.Options)) (*ecs.DescribeServicesOutput, error)
	ListTasks(context.Context, *ecs.ListTasksInput, ...func(*ecs.Options)) (*ecs.ListTasksOutput, error)
	DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error)
}

type cwAPI interface {
	GetMetricData(context.Context, *cloudwatch.GetMetricDataInput, ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error)
	DescribeAlarms(context.Context, *cloudwatch.DescribeAlarmsInput, ...func(*cloudwatch.Options)) (*cloudwatch.DescribeAlarmsOutput, error)
}

type logsAPI interface {
	StartQuery(context.Context, *cloudwatchlogs.StartQueryInput, ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.StartQueryOutput, error)
	GetQueryResults(context.Context, *cloudwatchlogs.GetQueryResultsInput, ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.GetQueryResultsOutput, error)
}

type Media struct {
	ui.Base
	every                        time.Duration
	env, cluster, service, group string
	region                       string
	ecs                          ecsAPI
	cw                           cwAPI
	logs                         logsAPI
	loaded                       bool
	running, desired, pending    int32
	revision                     string
	workers                      []Worker
	cpu, mem                     []float64
	queue                        []Point
	requeue                      float64
	scaleOut, scaleIn            string // alarm states
	jobs                         []Job  // newest first
	jobsAt                       time.Time
	jobsEvery                    time.Duration
	poll                         time.Duration
	st                           ui.TableState
}

func New(env, cluster, group string, every time.Duration) (ui.Pane, error) {
	cfg, err := awsx.Config(context.Background())
	if err != nil {
		return nil, err
	}
	return &Media{
		every: every, env: env, cluster: cluster, service: "media-worker-" + env, group: group,
		region: infra.Region(cfg),
		ecs:    ecs.NewFromConfig(cfg), cw: cloudwatch.NewFromConfig(cfg), logs: cloudwatchlogs.NewFromConfig(cfg),
		jobsEvery: 5 * time.Minute, poll: time.Second,
		st: ui.NewTableState(),
	}, nil
}

func (p *Media) fleet(ctx context.Context) error {
	r, err := p.ecs.DescribeServices(ctx, &ecs.DescribeServicesInput{Cluster: &p.cluster, Services: []string{p.service}})
	if err != nil {
		return infra.Err(err)
	}
	if len(r.Services) == 0 {
		return fmt.Errorf("service %s not found in %s", p.service, p.cluster)
	}
	s := r.Services[0]
	p.running, p.desired, p.pending = s.RunningCount, s.DesiredCount, s.PendingCount
	if td := aws.ToString(s.TaskDefinition); td != "" {
		p.revision = "rev " + td[strings.LastIndex(td, ":")+1:]
	}
	l, err := p.ecs.ListTasks(ctx, &ecs.ListTasksInput{Cluster: &p.cluster, ServiceName: &p.service, DesiredStatus: ecstypes.DesiredStatusRunning})
	if err != nil {
		return infra.Err(err)
	}
	p.workers = p.workers[:0]
	if len(l.TaskArns) == 0 {
		return nil
	}
	d, err := p.ecs.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: &p.cluster, Tasks: l.TaskArns})
	if err != nil {
		return infra.Err(err)
	}
	for _, t := range d.Tasks {
		arn := aws.ToString(t.TaskArn)
		p.workers = append(p.workers, Worker{
			ID:      arn[strings.LastIndex(arn, "/")+1:],
			Spot:    aws.ToString(t.CapacityProviderName) == "FARGATE_SPOT",
			Started: infra.Secs(t.StartedAt),
		})
	}
	sort.Slice(p.workers, func(i, k int) bool { return p.workers[i].Started < p.workers[k].Started })
	return nil
}

func (p *Media) metrics(ctx context.Context) error {
	sd := []infra.Dim{{Name: "ClusterName", Value: p.cluster}, {Name: "ServiceName", Value: p.service}}
	ed := []infra.Dim{{Name: "Environment", Value: p.env}}
	end := time.Now()
	r, err := p.cw.GetMetricData(ctx, &cloudwatch.GetMetricDataInput{
		MetricDataQueries: []cwtypes.MetricDataQuery{
			infra.Query("cpu", "AWS/ECS", "CPUUtilization", sd, "Average", 300, true),
			infra.Query("mem", "AWS/ECS", "MemoryUtilization", sd, "Average", 300, true),
			infra.Query("waiting", "Deelr/MediaWorker", "JobsWaiting", ed, "Maximum", 60, true),
			infra.Query("active", "Deelr/MediaWorker", "JobsActive", ed, "Maximum", 60, true),
			infra.Query("requeue", "Deelr/MediaWorker", "RequeueProblems", nil, "Sum", 86400, true),
		},
		StartTime: aws.Time(end.Add(-24 * time.Hour)),
		EndTime:   aws.Time(end),
		ScanBy:    cwtypes.ScanByTimestampAscending,
	})
	if err != nil {
		return infra.Err(err)
	}
	byID := map[string]cwtypes.MetricDataResult{}
	for _, res := range r.MetricDataResults {
		byID[aws.ToString(res.Id)] = res
	}
	p.cpu, p.mem = byID["cpu"].Values, byID["mem"].Values
	p.requeue = 0
	for _, v := range byID["requeue"].Values {
		p.requeue += v
	}
	p.queue = Merge(byID["waiting"].Timestamps, byID["waiting"].Values, byID["active"].Timestamps, byID["active"].Values)

	a, err := p.cw.DescribeAlarms(ctx, &cloudwatch.DescribeAlarmsInput{AlarmNames: []string{p.service + "-scale-out", p.service + "-scale-in"}})
	if err != nil {
		return infra.Err(err)
	}
	p.scaleOut, p.scaleIn = "", ""
	for _, al := range a.MetricAlarms {
		switch name := aws.ToString(al.AlarmName); {
		case strings.HasSuffix(name, "-scale-out"):
			p.scaleOut = string(al.StateValue)
		case strings.HasSuffix(name, "-scale-in"):
			p.scaleIn = string(al.StateValue)
		}
	}
	return nil
}

// Merge lines the two queue series up by minute; a minute missing from one reads as 0 waiting,
// or as just the waiting jobs.
func Merge(wt []time.Time, wv []float64, at []time.Time, av []float64) []Point {
	m := map[int64]*Point{}
	get := func(t time.Time) *Point {
		k := t.Unix()
		if m[k] == nil {
			m[k] = &Point{At: k, Active: -1}
		}
		return m[k]
	}
	for i := range min(len(wt), len(wv)) {
		get(wt[i]).Waiting = wv[i]
	}
	for i := range min(len(at), len(av)) {
		get(at[i]).Active = av[i]
	}
	out := make([]Point, 0, len(m))
	for _, pt := range m {
		if pt.Active < 0 {
			pt.Active = pt.Waiting
		}
		out = append(out, *pt)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].At < out[k].At })
	return out
}

const query = `filter @logStream like /^%s\// and @message like /media_worker (job|transcribe) (stop|exception)/
| fields @timestamp, @message | sort @timestamp desc | limit 2000`

func (p *Media) readJobs(ctx context.Context) error {
	end := time.Now()
	q, err := p.logs.StartQuery(ctx, &cloudwatchlogs.StartQueryInput{
		LogGroupName: &p.group,
		StartTime:    aws.Int64(end.Unix() - window),
		EndTime:      aws.Int64(end.Unix()),
		QueryString:  aws.String(fmt.Sprintf(query, regexp.QuoteMeta(p.env))),
	})
	if err != nil {
		return infra.Err(err)
	}
	for tries := 0; ; tries++ {
		r, err := p.logs.GetQueryResults(ctx, &cloudwatchlogs.GetQueryResultsInput{QueryId: q.QueryId})
		if err != nil {
			return infra.Err(err)
		}
		switch r.Status {
		case logtypes.QueryStatusComplete:
			p.jobs = Rows(r.Results)
			p.jobsAt = time.Now()
			return nil
		case logtypes.QueryStatusFailed, logtypes.QueryStatusCancelled, logtypes.QueryStatusTimeout:
			return fmt.Errorf("log query %s", strings.ToLower(string(r.Status)))
		}
		if tries > 60 {
			return fmt.Errorf("log query still running after a minute")
		}
		time.Sleep(p.poll)
	}
}

// Rows turns Logs Insights results into jobs, newest first.
func Rows(results [][]logtypes.ResultField) []Job {
	var out []Job
	for _, row := range results {
		var at int64
		var msg string
		for _, f := range row {
			switch aws.ToString(f.Field) {
			case "@timestamp":
				if t, err := time.Parse("2006-01-02 15:04:05.000", aws.ToString(f.Value)); err == nil {
					at = t.Unix()
				}
			case "@message":
				msg = aws.ToString(f.Value)
			}
		}
		if j, ok := ParseLine(at, msg); ok {
			out = append(out, j)
		}
	}
	sort.SliceStable(out, func(i, k int) bool { return out[i].At > out[k].At })
	return out
}

func (p *Media) Refresh() error {
	ctx := context.Background()
	if err := p.fleet(ctx); err != nil {
		return err
	}
	if err := p.metrics(ctx); err != nil {
		return err
	}
	if p.jobsAt.IsZero() || time.Since(p.jobsAt) >= p.jobsEvery {
		if err := p.readJobs(ctx); err != nil {
			return err
		}
	}
	p.loaded = true
	ui.Clamp(&p.st.Sel, len(p.encodes()))
	return nil
}

// encodes are the media jobs (not transcribes), newest first: the table's rows.
func (p *Media) encodes() []Job {
	var out []Job
	for _, j := range p.jobs {
		if j.Kind == "job" {
			out = append(out, j)
		}
	}
	return out
}

func (p *Media) lastDone() int64 {
	for _, j := range p.jobs {
		if !j.Failed {
			return j.At
		}
	}
	return 0
}

func (p *Media) issues() []Issue {
	return Diagnose(ui.Now(), p.queue, p.lastDone(), p.requeue, len(p.workers))
}

func (p *Media) now() (waiting, running float64, ok bool) {
	if len(p.queue) == 0 {
		return 0, 0, false
	}
	last := p.queue[len(p.queue)-1]
	return last.Waiting, last.Active - last.Waiting, true
}

func (p *Media) Name() string { return "Media" }

func (p *Media) Title() ui.Line {
	return ui.LT(p.service+" · "+p.cluster+" · "+p.region, ui.Fg(ui.Muted()))
}

func (p *Media) Hints() []ui.Hint {
	return []ui.Hint{{Key: "↑↓", Desc: "jobs"}, {Key: "o", Desc: "ECS console"}, {Key: "l", Desc: "logs"}}
}

func (p *Media) Every() time.Duration { return p.every }

func (p *Media) Status() ui.Status {
	if !p.loaded {
		return ui.Status{State: "working", Msg: "loading"}
	}
	msg := fmt.Sprintf("%d workers", len(p.workers))
	w, r, ok := p.now()
	if ok {
		msg += fmt.Sprintf(" · %.0f waiting · %.0f running", w, r)
	}
	day := Summarize(p.jobs, ui.Now()-86400)
	msg += fmt.Sprintf(" · %d done 24h", day.Done)
	if day.Failed > 0 {
		msg += fmt.Sprintf(" · %d failed", day.Failed)
	}
	issues := p.issues()
	state := "idle"
	switch {
	case len(issues) > 0 && issues[0].Bad, day.Failed > 0, p.running < p.desired:
		state = "error"
	case ok && w+r > 0, p.pending > 0:
		state = "working"
	}
	if len(issues) > 0 {
		msg += " · " + issues[0].Msg
	}
	return ui.Status{State: state, Msg: msg}
}

func (p *Media) Key(ev *tcell.EventKey) error {
	r := p.region
	switch {
	case ui.IsRune(ev, 'o'):
		ui.OpenURL(fmt.Sprintf("https://%s.console.aws.amazon.com/ecs/v2/clusters/%s/services/%s/health?region=%s", r, p.cluster, p.service, r))
	case ui.IsRune(ev, 'l'):
		ui.OpenURL(fmt.Sprintf("https://%s.console.aws.amazon.com/cloudwatch/home?region=%s#logsV2:log-groups/log-group/%s", r, r, p.group))
	default:
		ui.Nav(&p.st.Sel, len(p.encodes()), ev, 10)
	}
	return nil
}

func secs(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	if ms < 60_000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	}
	return ui.Dur(ms / 1000)
}

func (p *Media) Draw(b *ui.Buffer, area ui.Rect) {
	issues := p.issues()
	ih := 0
	if p.loaded && len(issues) > 0 {
		ih = len(issues) + 2
	}
	parts := ui.Vertical(area, 0, ui.Len(7), ui.Len(ih), ui.Len(6), ui.Min(4))
	p.drawFleet(b, parts[0])
	if ih > 0 {
		p.drawIssues(b, parts[1], issues)
	}
	p.drawThroughput(b, parts[2])
	p.drawJobs(b, parts[3])
}

func (p *Media) drawFleet(b *ui.Buffer, r ui.Rect) {
	muted := ui.Muted()
	right := ui.LT(" loading… ", ui.Fg(muted))
	if p.loaded {
		spot := 0
		for _, w := range p.workers {
			if w.Spot {
				spot++
			}
		}
		color := ui.Green()
		if p.running < p.desired {
			color = ui.Red()
		}
		scaling := "steady"
		switch {
		case p.scaleOut == "ALARM":
			scaling = "scaling out"
		case p.scaleIn == "ALARM" && p.desired > 1:
			scaling = "scaling in"
		}
		right = ui.L(
			ui.C(fmt.Sprintf(" %d/%d workers ", p.running, p.desired), color),
			ui.C(fmt.Sprintf("· %d spot · %d on-demand · %s · %s ", spot, len(p.workers)-spot, scaling, p.revision), muted),
		)
	}
	inner := ui.Panel{Title: ui.LT(fmt.Sprintf(" %s Workers ", infra.BOX.S()), ui.Style{}), Right: right}.Draw(b, r)
	cols := ui.Horizontal(inner, 3, ui.Fill(1), ui.Fill(1), ui.Fill(1))
	last := func(v []float64) (*float64, *float64) {
		if len(v) == 0 {
			return nil, nil
		}
		x := v[len(v)-1]
		return &x, infra.Opt(x/100, true)
	}
	v, ratio := last(p.cpu)
	infra.Tile(b, cols[0], infra.CPU, "CPU", v, "%", "avg · 24h", p.cpu, ratio)
	v, ratio = last(p.mem)
	infra.Tile(b, cols[1], infra.MEM, "Memory", v, "%", "avg · 24h", p.mem, ratio)

	w, run, ok := p.now()
	var active []float64
	for _, pt := range p.queue {
		active = append(active, pt.Active)
	}
	sub := "waiting + running · 24h"
	var load *float64
	if ok {
		capacity := float64(max(len(p.workers), 1) * perNode)
		sub = fmt.Sprintf("%.0f waiting · %.0f/%.0f busy", w, run, capacity)
		load = infra.Opt(math.Min(run/capacity, 1), true)
	}
	infra.Tile(b, cols[2], QUEUE, "Queue", infra.Opt(w+run, ok), "", sub, active, load)
}

func (p *Media) drawIssues(b *ui.Buffer, r ui.Rect, issues []Issue) {
	inner := ui.Panel{Title: ui.L(ui.C(" "+ui.WARN.S()+" ", ui.Red()), ui.S("Stuck? ", ui.Style{Bold: true}))}.Draw(b, r)
	for i, is := range issues {
		color := ui.Yellow()
		if is.Bad {
			color = ui.Red()
		}
		b.SetLine(inner.Row(i), ui.L(ui.C(ui.WARN.S()+" ", color), ui.S(is.Msg, ui.Style{})))
	}
}

func (p *Media) drawThroughput(b *ui.Buffer, r ui.Rect) {
	muted := ui.Fg(ui.Muted())
	right := ui.Line{}
	if !p.jobsAt.IsZero() {
		when := ui.Ago(p.jobsAt.Unix())
		if when != "now" {
			when += " ago"
		}
		right = ui.LT(fmt.Sprintf(" from logs · %s ", when), muted)
	}
	inner := ui.Panel{Title: ui.LT(fmt.Sprintf(" %s Throughput ", BOLT.S()), ui.Style{}), Right: right}.Draw(b, r)
	now := ui.Now()
	var rows []ui.Row
	for _, w := range []struct {
		label string
		since int64
	}{{"24h", now - 86400}, {"7d", now - 7*86400}, {"30d", now - window}} {
		s := Summarize(p.jobs, w.since)
		failed := ui.LT("0 failed", muted)
		if s.Failed > 0 {
			failed = ui.L(ui.C(fmt.Sprintf("%d failed", s.Failed), ui.Red()))
		}
		speed := "—"
		if s.HasSpeed {
			speed = fmt.Sprintf("%.1f×", s.Speed)
		}
		notes := fmt.Sprintf("%d transcribed", s.Transcribed)
		if s.Silent > 0 {
			notes += fmt.Sprintf(", %d silent", s.Silent)
		}
		if s.Done > 0 {
			notes = fmt.Sprintf("%d%% copied · ", s.Copied*100/s.Done) + notes
		}
		rows = append(rows, ui.R(
			ui.LT(w.label, ui.Style{Bold: true}),
			ui.LT(fmt.Sprintf("%d done", s.Done), ui.Style{}),
			failed,
			ui.LT(secs(s.MedianMs), ui.Style{}),
			ui.LT(secs(s.P95Ms), ui.Style{}),
			ui.LT(speed, ui.Style{Bold: true}),
			ui.LT(notes, muted),
		))
	}
	ui.Table{
		Cols:    []ui.Constraint{ui.Len(3), ui.Len(8), ui.Len(8), ui.Len(6), ui.Len(6), ui.Len(6), ui.Min(10)},
		Header:  []ui.Line{{}, ui.LT("Videos", ui.Style{}), {}, ui.LT("Took", ui.Style{}), ui.LT("p95", ui.Style{}), ui.LT("Speed", ui.Style{}), {}},
		Rows:    rows,
		Spacing: 2,
	}.Draw(b, inner, nil)
}

func (p *Media) drawJobs(b *ui.Buffer, r ui.Rect) {
	muted := ui.Fg(ui.Muted())
	jobs := p.encodes()
	block := ui.Panel{Title: ui.LT(fmt.Sprintf(" %s Recent videos ", FILM.S()), ui.Style{}), Right: ui.LT(fmt.Sprintf(" %d in 30d ", len(jobs)), muted)}
	if len(jobs) == 0 {
		msg := "Loading jobs…"
		if !p.jobsAt.IsZero() {
			msg = "No videos processed in 30 days"
		}
		ui.EmptyState(b, block.Draw(b, r), FILM.S(), ui.Muted(), msg, "")
		return
	}
	var rows []ui.Row
	for _, j := range jobs {
		icon, color := ui.OK.S(), ui.Green()
		detail := ui.LT(j.Mode, muted)
		if j.Failed {
			icon, color = ui.FAIL.S(), ui.Red()
			detail = ui.LT(j.Reason, ui.Fg(ui.Red()))
		}
		speed := ""
		if v, ok := j.Speed(); ok {
			speed = fmt.Sprintf("%.1f×", v)
		}
		rows = append(rows, ui.R(
			ui.LT(icon, ui.Fg(color)),
			ui.LT(ui.Local(j.At, "Jan 02 15:04"), muted),
			ui.LT(j.ID, muted),
			ui.LT(secs(j.MediaMs), ui.Style{}),
			ui.LT(secs(j.TookMs), ui.Style{}),
			ui.LT(speed, ui.Style{Bold: true}),
			detail,
		))
	}
	ui.Table{
		Cols:      []ui.Constraint{ui.Len(1), ui.Len(12), ui.Len(7), ui.Len(7), ui.Len(7), ui.Len(6), ui.Min(8)},
		Header:    []ui.Line{{}, ui.LT("Finished", ui.Style{}), ui.LT("Job", ui.Style{}), ui.LT("Video", ui.Style{}), ui.LT("Took", ui.Style{}), ui.LT("Speed", ui.Style{}), ui.LT("Mode", ui.Style{})},
		Rows:      rows,
		Spacing:   2,
		Highlight: true,
		Block:     &block,
	}.Draw(b, r, &p.st)
	ui.Scrollbar(b, r, len(rows), max(p.st.Sel, 0), r.H-3)
}
