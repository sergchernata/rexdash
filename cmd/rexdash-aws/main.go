// rexdash-aws: the rexdash panes that need the AWS SDK. Usually started through rexdash,
// which hands these commands off so only AWS panes pay for loading the SDK.
//
//	rexdash pipeline NAME [-i SECS]                    CodePipeline stages, runs, build logs
//	rexdash infra    CLUSTER [SERVICE] [DB|-] [--worker FAMILY] [-i SECS]  ECS + RDS health, tasks, events (- for no DB)
//	rexdash fleet    [-i SECS]                         every ECS service and RDS instance
//	rexdash billing  [-i SECS]                         AWS spend by month, projection, services
//	rexdash terraform [BUCKET [KEY]] [-i SECS]         S3 state apply history and lock
//	rexdash logs     GROUP [--stream PREFIX] [--since 15m] [--hide TEXT]...  CloudWatch live tail
//	rexdash media    [ENV [CLUSTER [LOG_GROUP]]] [-i SECS]  media_worker fleet: workers, queue, stuck jobs, video speeds
//
// AWS uses the normal credential chain (AWS_PROFILE, AWS_REGION, ~/.aws).
package main

import (
	"errors"
	"os"
	"time"

	"rexdash/internal/app"
	"rexdash/internal/billing"
	"rexdash/internal/cli"
	"rexdash/internal/fleet"
	"rexdash/internal/infra"
	"rexdash/internal/logs"
	"rexdash/internal/media"
	"rexdash/internal/pipeline"
	"rexdash/internal/tfstate"
	"rexdash/internal/ui"
)

const usage = "usage: rexdash-aws <pipeline NAME|infra CLUSTER [SERVICE] [DB|-] [--worker FAMILY]|fleet|billing|terraform [BUCKET [KEY]]|logs GROUP|media [ENV [CLUSTER [LOG_GROUP]]]> [-i SECS] [--stream PREFIX] [--since 15m] [--hide TEXT]"

func pane(a cli.Args) (ui.Pane, error) {
	every := func(d time.Duration) time.Duration { return app.Every(a, d) }
	pos := func(i int, def string) string { return app.Pos(a, i, def) }
	switch a.Cmd {
	case "billing":
		return billing.New(every(6 * time.Hour))
	case "fleet":
		return fleet.New(every(5 * time.Minute))
	case "terraform":
		return tfstate.New(pos(0, ""), pos(1, ""), every(5*time.Minute))
	case "pipeline":
		if len(a.Pos) > 0 {
			return pipeline.New(a.Pos[0], every(30*time.Second))
		}
	case "infra":
		if len(a.Pos) > 0 {
			service := pos(1, a.Pos[0])
			db := pos(2, service)
			if db == "-" { // a service without a database
				db = ""
			}
			return infra.New(a.Pos[0], service, db, a.Worker, every(60*time.Second))
		}
	case "media":
		return media.New(pos(0, "production"), pos(1, "flow"), pos(2, "media-worker"), every(60*time.Second))
	case "logs":
		if len(a.Pos) > 0 {
			return logs.New(a.Pos[0], a.Stream, a.Since, a.Hide)
		}
	}
	return nil, errors.New(usage)
}

func main() {
	app.TuneMemory()
	app.Show(pane(cli.Parse(os.Args[1:])))
}
