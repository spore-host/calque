package plan

import (
	"context"
	"errors"
	"strings"
	"testing"

	spawnaws "github.com/spore-host/spawn/pkg/aws"

	"github.com/spore-host/calque/internal/awstest"
	"github.com/spore-host/calque/internal/lifecyclemark"
	"github.com/spore-host/calque/internal/lifecyclemark/marktest"
)

// ---- calque#252: the real-run role and the NFS security group mark first -----

// recorded wraps h so each call it answers is appended to lease's events as
// "aws:<service>.<operation>", in the order the marks' own calls are.
func recorded(lease *marktest.Lease, service string, h awstest.Handler) awstest.Handler {
	return func(op string, in any) (any, error) {
		lease.Record("aws:" + service + "." + op)
		return h(op, in)
	}
}

// checkMarkedFirst fails t unless events start with the lease's calls, all
// before the first AWS call, and there is an AWS call.
func checkMarkedFirst(t *testing.T, what string, events []string) {
	t.Helper()
	if len(events) == 0 || !strings.HasPrefix(events[0], "lease:") {
		t.Fatalf("%s: the first call was not the lease mark: %v", what, events)
	}
	seenAWS := false
	for _, e := range events {
		switch {
		case strings.HasPrefix(e, "aws:"):
			seenAWS = true
		case seenAWS:
			t.Fatalf("%s: lease call %s came after a create: %v", what, e, events)
		}
	}
	if !seenAWS {
		t.Fatalf("%s made no AWS call: %v", what, events)
	}
}

func awsCalls(events []string) []string {
	var out []string
	for _, e := range events {
		if strings.HasPrefix(e, "aws:") {
			out = append(out, e)
		}
	}
	return out
}

// planCreators are the two creators here, over one recording lease.
var planCreators = map[string]func(ctx context.Context, lease *marktest.Lease) error{
	"RealRunInstanceProfile": func(ctx context.Context, lease *marktest.Lease) error {
		f := awstest.NewIAM()
		cfg := awstest.Config(awstest.Services{
			"IAM": recorded(lease, "IAM", f.Handle), "STS": recorded(lease, "STS", awstest.STS("111122223333")),
		})
		_, err := RealRunInstanceProfile(ctx, spawnaws.NewClientFromConfig(cfg), "us-east-1", "my-bucket")
		return err
	},
	"EnsureNFSSecurityGroup": func(ctx context.Context, lease *marktest.Lease) error {
		e := &ec2SG{}
		cfg := awstest.Config(awstest.Services{"EC2": recorded(lease, "EC2", e.handle)})
		_, err := EnsureNFSSecurityGroup(ctx, cfg, "vpc-1")
		return err
	},
}

// TestPlanCreators_MarkTheLeaseFirst: the real-run role and profile, and the
// NFS security group, are made only after calque's lease is marked; while a
// teardown holds the lease neither makes any AWS call, and the error says a
// teardown is running; a refused lease is not a teardown, and they go on.
func TestPlanCreators_MarkTheLeaseFirst(t *testing.T) {
	ctx := context.Background()
	for name, create := range planCreators {
		t.Run(name+"/marks first", func(t *testing.T) {
			var events []string
			lease := marktest.Install(t, &events)
			if err := create(ctx, lease); err != nil {
				t.Fatal(err)
			}
			checkMarkedFirst(t, name, lease.Events())
			if !lease.Marked(t) {
				t.Errorf("%s: calque's lease item is not marked active", name)
			}
		})
		t.Run(name+"/refused while a teardown runs", func(t *testing.T) {
			var events []string
			lease := marktest.Install(t, &events)
			lease.Hold(t)
			err := create(ctx, lease)
			if !errors.Is(err, lifecyclemark.ErrTeardownRunning) {
				t.Fatalf("%s while a teardown runs: %v, want ErrTeardownRunning", name, err)
			}
			if !strings.Contains(err.Error(), "try again once it has finished") {
				t.Errorf("%s: the error does not tell the user what to do: %v", name, err)
			}
			if calls := awsCalls(lease.Events()); len(calls) != 0 {
				t.Errorf("%s made AWS calls while a teardown ran: %v", name, calls)
			}
		})
		t.Run(name+"/creates when the lease is refused", func(t *testing.T) {
			var events []string
			lease := marktest.Install(t, &events)
			lease.Deny("AccessDeniedException")
			if err := create(ctx, lease); err != nil {
				t.Fatalf("%s with a refused lease: %v, want it created", name, err)
			}
			if len(awsCalls(lease.Events())) == 0 {
				t.Errorf("%s made no AWS call", name)
			}
			if lease.User.Len() != 0 {
				t.Errorf("a refused mark showed the user %q", lease.User.String())
			}
		})
	}
}
