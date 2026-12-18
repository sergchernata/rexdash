package infra

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
)

// A service without a database: RDS is never asked, and the pane shows only ECS.
func TestServiceWithoutDatabase(t *testing.T) {
	e, r, c := healthy()
	r.err = &smithy.GenericAPIError{Code: "DBInstanceNotFound", Message: "should not be called"}
	p := newPane(e, r, c)
	p.db = ""
	if err := p.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if got := strings.Join(c.returned, ","); got != "cpu,mem,disk" {
		t.Errorf("metrics asked for %s", got)
	}
	if len(c.inputs) != 1 {
		t.Errorf("%d metric calls, want only the 3h ECS one", len(c.inputs))
	}
	if s := p.Status(); s.Msg != "2/2 tasks · CPU 30% · MEM 60%" {
		t.Errorf("status %+v", s)
	}
	text := draw(p).Text()
	if strings.Contains(text, "RDS") {
		t.Errorf("RDS section drawn:\n%s", text)
	}
	find(t, draw(p), "Tasks")
	for _, h := range p.Hints() {
		if h.Key == "d" {
			t.Error("RDS console hint without a database")
		}
	}
}

// A turned-off app: its service and database were deleted. The pane says so quietly
// instead of failing every refresh.
func TestTurnedOff(t *testing.T) {
	gone := &smithy.GenericAPIError{Code: "DBInstanceNotFound", Message: "DBInstance appdb not found."}
	for _, c := range []struct {
		name string
		edit func(*fakeECS, *fakeRDS)
		want string
	}{
		{"service and db", func(e *fakeECS, r *fakeRDS) { e.svc = nil; r.err = gone }, "off · service deleted · DB deleted"},
		{"cluster", func(e *fakeECS, r *fakeRDS) {
			e.descErr = &smithy.GenericAPIError{Code: "ClusterNotFoundException", Message: "Cluster not found."}
			r.err = gone
		}, "off · service deleted · DB deleted"},
		{"inactive service", func(e *fakeECS, _ *fakeRDS) { e.svc.Status = aws.String("INACTIVE") }, "off · service deleted"},
		{"db only", func(_ *fakeECS, r *fakeRDS) { r.err = gone }, "2/2 tasks · DB deleted · CPU 30% · MEM 60%"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, r, cw := healthy()
			c.edit(e, r)
			p := newPane(e, r, cw)
			if err := p.Refresh(); err != nil {
				t.Fatalf("refresh: %v", err)
			}
			if s := p.Status(); s.Msg != c.want || s.State == "error" {
				t.Errorf("status %+v, want %q", s, c.want)
			}
			b := draw(p)
			if strings.Contains(c.want, "DB deleted") {
				find(t, b, "deleted")
			}
		})
	}
}
