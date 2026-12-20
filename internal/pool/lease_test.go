package pool

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	spawnaws "github.com/spore-host/spawn/pkg/aws"

	"github.com/spore-host/calque/internal/awstest"
	"github.com/spore-host/calque/internal/lifecyclemark"
	"github.com/spore-host/calque/internal/lifecyclemark/marktest"
)

// ---- calque#252: every creator marks calque's lifecycle lease first ----------

// recorded wraps h so each call it answers is appended to lease's events as
// "aws:<service>.<operation>", in the order the marks' own calls are.
func recorded(lease *marktest.Lease, service string, h awstest.Handler) awstest.Handler {
	return func(op string, in any) (any, error) {
		lease.Record("aws:" + service + "." + op)
		return h(op, in)
	}
}

// awsCalls are the events that are AWS calls, not lease calls.
func awsCalls(events []string) []string {
	var out []string
	for _, e := range events {
		if strings.HasPrefix(e, "aws:") {
			out = append(out, e)
		}
	}
	return out
}

// markedFirst fails t unless events start with the lease's calls and every
// one of them comes before the first AWS call.
func markedFirst(t *testing.T, what string, events []string) {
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
		t.Fatalf("%s made no AWS call at all: %v", what, events)
	}
}

// queueCreators are the two queue creators, over one client.
var queueCreators = map[string]func(ctx context.Context, cfg awssdk.Config, c SQSAPI) (*SQSQueue, error){
	"CreatePoolQueue": func(ctx context.Context, cfg awssdk.Config, c SQSAPI) (*SQSQueue, error) {
		return CreatePoolQueue(ctx, cfg, c, "llama", 900)
	},
	"CreateRunQueue": func(ctx context.Context, cfg awssdk.Config, c SQSAPI) (*SQSQueue, error) {
		return CreateRunQueue(ctx, cfg, c, "run-9", 900)
	},
}

// TestQueueCreators_MarkTheLeaseBeforeCreateQueue: both queue creators mark
// calque's global item before their CreateQueue, and the mark lands.
func TestQueueCreators_MarkTheLeaseBeforeCreateQueue(t *testing.T) {
	for name, create := range queueCreators {
		t.Run(name, func(t *testing.T) {
			var events []string
			lease := marktest.Install(t, &events)
			svc := &sqsService{}
			cfg := awstest.Config(awstest.Services{"SQS": recorded(lease, "SQS", svc.handle)})
			if _, err := create(context.Background(), cfg, sqs.NewFromConfig(cfg)); err != nil {
				t.Fatal(err)
			}
			markedFirst(t, name, lease.Events())
			if !lease.Marked(t) {
				t.Errorf("%s: calque's lease item is not marked active", name)
			}
		})
	}
}

// TestQueueCreators_RefuseWhileATeardownRuns: while a teardown holds calque's
// lease all through the mark's wait, a queue creator returns
// ErrTeardownRunning and makes no SQS call.
func TestQueueCreators_RefuseWhileATeardownRuns(t *testing.T) {
	for name, create := range queueCreators {
		t.Run(name, func(t *testing.T) {
			var events []string
			lease := marktest.Install(t, &events)
			lease.Hold(t)
			svc := &sqsService{}
			cfg := awstest.Config(awstest.Services{"SQS": recorded(lease, "SQS", svc.handle)})
			_, err := create(context.Background(), cfg, sqs.NewFromConfig(cfg))
			if !errors.Is(err, lifecyclemark.ErrTeardownRunning) {
				t.Fatalf("%s while a teardown runs: %v, want ErrTeardownRunning", name, err)
			}
			if !strings.Contains(err.Error(), "a teardown of calque's resources is running") {
				t.Errorf("%s: the error does not say a teardown is running: %v", name, err)
			}
			if calls := awsCalls(lease.Events()); len(calls) != 0 {
				t.Errorf("%s made AWS calls while a teardown ran: %v", name, calls)
			}
		})
	}
}

// TestQueueCreators_CreateWhenTheLeaseFails: a mark that is refused (the
// identity lacks the DynamoDB actions), throttled, or cannot reach the table
// is not a teardown: the queue is created, and the user sees nothing.
func TestQueueCreators_CreateWhenTheLeaseFails(t *testing.T) {
	fails := map[string]func(*marktest.Lease){
		"refused":     func(l *marktest.Lease) { l.Deny("AccessDeniedException") },
		"throttled":   func(l *marktest.Lease) { l.Deny("ThrottlingException") },
		"unreachable": func(l *marktest.Lease) { l.Table.Err = func(string, any) error { return dialErr() } },
	}
	for name, create := range queueCreators {
		for how, fail := range fails {
			t.Run(name+"/"+how, func(t *testing.T) {
				var events []string
				lease := marktest.Install(t, &events)
				fail(lease)
				svc := &sqsService{}
				cfg := awstest.Config(awstest.Services{"SQS": recorded(lease, "SQS", svc.handle)})
				if _, err := create(context.Background(), cfg, sqs.NewFromConfig(cfg)); err != nil {
					t.Fatalf("%s with a %s lease: %v, want the queue created", name, how, err)
				}
				if svc.create == nil {
					t.Fatalf("%s with a %s lease made no CreateQueue", name, how)
				}
				if lease.User.Len() != 0 {
					t.Errorf("a %s mark showed the user %q", how, lease.User.String())
				}
				if !strings.Contains(lease.Debug.String(), "calque's global scope (us-east-1)") {
					t.Errorf("a %s mark left no debug line: %q", how, lease.Debug.String())
				}
			})
		}
	}
}

func dialErr() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}
}

// sendService answers SendMessage, recording each body.
type sendService struct{ bodies []string }

func (s *sendService) handle(op string, in any) (any, error) {
	if v, ok := in.(*sqs.SendMessageInput); ok {
		s.bodies = append(s.bodies, awssdk.ToString(v.MessageBody))
		return &sqs.SendMessageOutput{MessageId: awssdk.String("m-1")}, nil
	}
	return nil, awstest.Unhandled("SQS", op)
}

// TestSubmit_MarksTheLeaseBeforeSendMessage: a claim is sent only after the
// mark, and not at all while a teardown runs.
func TestSubmit_MarksTheLeaseBeforeSendMessage(t *testing.T) {
	ref := ClaimRef{RunID: "run-1", Model: "llama"}
	t.Run("marks first", func(t *testing.T) {
		var events []string
		lease := marktest.Install(t, &events)
		svc := &sendService{}
		cfg := awstest.Config(awstest.Services{"SQS": recorded(lease, "SQS", svc.handle)})
		q := &SQSQueue{client: sqs.NewFromConfig(cfg), url: "https://sqs.test/calque-pool-llama"}
		if err := q.Submit(context.Background(), cfg, ref); err != nil {
			t.Fatal(err)
		}
		markedFirst(t, "Submit", lease.Events())
		if len(svc.bodies) != 1 {
			t.Errorf("Submit sent %d messages, want 1", len(svc.bodies))
		}
	})
	t.Run("refused while a teardown runs", func(t *testing.T) {
		var events []string
		lease := marktest.Install(t, &events)
		lease.Hold(t)
		svc := &sendService{}
		cfg := awstest.Config(awstest.Services{"SQS": recorded(lease, "SQS", svc.handle)})
		q := &SQSQueue{client: sqs.NewFromConfig(cfg), url: "https://sqs.test/calque-pool-llama"}
		err := q.Submit(context.Background(), cfg, ref)
		if !errors.Is(err, lifecyclemark.ErrTeardownRunning) {
			t.Fatalf("Submit while a teardown runs: %v, want ErrTeardownRunning", err)
		}
		if len(svc.bodies) != 0 {
			t.Errorf("Submit sent a claim while a teardown ran: %v", svc.bodies)
		}
	})
	t.Run("sends when the lease is refused", func(t *testing.T) {
		var events []string
		lease := marktest.Install(t, &events)
		lease.Deny("AccessDeniedException")
		svc := &sendService{}
		cfg := awstest.Config(awstest.Services{"SQS": recorded(lease, "SQS", svc.handle)})
		q := &SQSQueue{client: sqs.NewFromConfig(cfg), url: "https://sqs.test/calque-pool-llama"}
		if err := q.Submit(context.Background(), cfg, ref); err != nil {
			t.Fatalf("Submit with a refused lease: %v, want the claim sent", err)
		}
		if len(svc.bodies) != 1 {
			t.Errorf("Submit sent %d messages, want 1", len(svc.bodies))
		}
	})
}

// anyCall answers every operation of every service a provisioning path can
// reach with an error, after recording it: these tests only need to see
// whether a call was made, and in what order against the mark.
func anyCall(lease *marktest.Lease) awstest.Services {
	svcs := awstest.Services{}
	for _, s := range []string{"EC2", "IAM", "SSM", "STS", "SQS", "S3", "Pricing"} {
		svcs[s] = recorded(lease, s, func(op string, _ any) (any, error) {
			return nil, &awstest.APIError{Code: "Stopped", Message: "marktest: this test stops at the first AWS call"}
		})
	}
	return svcs
}

// provisioners are the worker launchers: a pool's first workers, a pool's
// scale-up, and a fleet run's workers.
var provisioners = map[string]func(ctx context.Context, c *spawnaws.Client) error{
	"ProvisionWorkers": func(ctx context.Context, c *spawnaws.Client) error {
		return ProvisionWorkers(ctx, c, CreateConfig{Model: "llama", Region: "us-east-1", InstanceType: "g6.xlarge", Workers: 1})
	},
	"ScaleWorkers": func(ctx context.Context, c *spawnaws.Client) error {
		return ScaleWorkers(ctx, c, CreateConfig{Model: "llama", Region: "us-east-1", InstanceType: "g6.xlarge", Workers: 1}, 1)
	},
	"ProvisionFleetWorkers": func(ctx context.Context, c *spawnaws.Client) error {
		return ProvisionFleetWorkers(ctx, c, FleetCreateConfig{RunID: "run-9", Region: "us-east-1", InstanceType: "g6.xlarge", Workers: 1})
	},
}

// TestProvisioners_MarkTheLeaseFirst: each worker launcher marks before its
// first AWS call; while a teardown runs it refuses with ErrTeardownRunning
// and makes no AWS call at all; with a refused lease it goes on.
func TestProvisioners_MarkTheLeaseFirst(t *testing.T) {
	for name, provision := range provisioners {
		t.Run(name+"/marks first", func(t *testing.T) {
			var events []string
			lease := marktest.Install(t, &events)
			c := spawnaws.NewClientFromConfig(awstest.Config(anyCall(lease)))
			if err := provision(context.Background(), c); errors.Is(err, lifecyclemark.ErrTeardownRunning) {
				t.Fatalf("%s with no teardown: %v", name, err)
			}
			markedFirst(t, name, lease.Events())
			if !lease.Marked(t) {
				t.Errorf("%s: calque's lease item is not marked active", name)
			}
		})
		t.Run(name+"/refused while a teardown runs", func(t *testing.T) {
			var events []string
			lease := marktest.Install(t, &events)
			lease.Hold(t)
			c := spawnaws.NewClientFromConfig(awstest.Config(anyCall(lease)))
			err := provision(context.Background(), c)
			if !errors.Is(err, lifecyclemark.ErrTeardownRunning) {
				t.Fatalf("%s while a teardown runs: %v, want ErrTeardownRunning", name, err)
			}
			if calls := awsCalls(lease.Events()); len(calls) != 0 {
				t.Errorf("%s made AWS calls while a teardown ran: %v", name, calls)
			}
		})
		t.Run(name+"/goes on when the lease is refused", func(t *testing.T) {
			var events []string
			lease := marktest.Install(t, &events)
			lease.Deny("AccessDeniedException")
			c := spawnaws.NewClientFromConfig(awstest.Config(anyCall(lease)))
			if err := provision(context.Background(), c); errors.Is(err, lifecyclemark.ErrTeardownRunning) {
				t.Fatalf("%s with a refused lease: %v", name, err)
			}
			if calls := awsCalls(lease.Events()); len(calls) == 0 {
				t.Errorf("%s stopped at a refused lease: it made no AWS call", name)
			}
		})
	}
}
