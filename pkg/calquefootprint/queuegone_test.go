package calquefootprint

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/spore-host/libs/footprint"

	"github.com/spore-host/calque/internal/awstest"
)

// unreachable makes SQS answer the queue name, in us-east-1, as one that
// does not exist while ListQueues still lists it: what SQS does for a queue
// its caller may not reach (calque#281). It takes effect once on is set.
func unreachable(a *awstest.Account, name string, ops ...string) *atomic.Bool {
	var on atomic.Bool
	a.Hook = func(service, region, op string, in any) error {
		if service != "SQS" || region != "us-east-1" || !on.Load() {
			return nil
		}
		for _, o := range ops {
			if o != op {
				continue
			}
			switch v := in.(type) {
			case *sqs.GetQueueUrlInput:
				if aws.ToString(v.QueueName) == name {
					return &sqstypes.QueueDoesNotExist{Message: aws.String("The specified queue does not exist.")}
				}
			default:
				return &sqstypes.QueueDoesNotExist{Message: aws.String("The specified queue does not exist.")}
			}
		}
		return nil
	}
	return &on
}

// A queue SQS says does not exist, but ListQueues still lists, fails the
// step at the re-check and is kept: it is never counted deleted, so the
// teardown does not finish with it left (calque#281).
func TestUnreachableQueueFailsTheStep(t *testing.T) {
	for _, op := range []string{"GetQueueUrl", "GetQueueAttributes"} {
		t.Run(op, func(t *testing.T) {
			a := seed()
			idle := PoolQueueName("org/idle")
			on := unreachable(a, idle, op)
			fp, c := inventory(t, a)
			if op == "GetQueueAttributes" {
				// Only the re-check's read of the idle queue, not the others'.
				a.Hook = hookOnlyFor(a, idle, a.Hook)
			}
			on.Store(true)
			plan, err := footprint.NewPlan(Tool, Patterns(), fp.Report.Resources)
			if err != nil {
				t.Fatal(err)
			}
			d := NewDeleter(c, DeleterOptions{Regions: []string{"us-east-1", "us-west-2"}, Now: func() time.Time { return now }})
			res, err := footprint.Execute(context.Background(), plan, footprint.ModeReap, d, localLease(t))
			if err == nil {
				t.Error("Execute reported no failure")
			}
			q := outcome(t, res, TypeQueue, idle)
			if q.Outcome != footprint.OutcomeFailed || !errors.Is(q.Err, ErrQueueUnreachable) || errors.Is(q.Err, footprint.ErrNotFound) {
				t.Errorf("unreachable queue: %s %q %v; want failed with ErrQueueUnreachable", q.Outcome, q.Reason, q.Err)
			}
			if !a.HasQueue("us-east-1", idle) {
				t.Error("the unreachable queue is gone")
			}
		})
	}
}

// hookOnlyFor narrows a GetQueueAttributes hook to the queue name's URL.
func hookOnlyFor(a *awstest.Account, name string, h func(service, region, op string, in any) error) func(service, region, op string, in any) error {
	u := "/" + acct + "/" + name
	return func(service, region, op string, in any) error {
		if v, ok := in.(*sqs.GetQueueAttributesInput); ok && !strings.HasSuffix(aws.ToString(v.QueueUrl), u) {
			return nil
		}
		return h(service, region, op, in)
	}
}

// A queue that really is gone is still gone: absent from ListQueues too.
func TestGoneQueueIsGone(t *testing.T) {
	a := seed()
	fp, c := inventory(t, a)
	idle := PoolQueueName("org/idle")
	plan, err := footprint.NewPlan(Tool, Patterns(), fp.Report.Resources)
	if err != nil {
		t.Fatal(err)
	}
	// Gone between the plan and the teardown.
	sq, _ := c.SQS("us-east-1")
	if err := DeleteQueueIfExists(context.Background(), sq, idle); err != nil {
		t.Fatal(err)
	}
	d := NewDeleter(c, DeleterOptions{Regions: []string{"us-east-1", "us-west-2"}, Now: func() time.Time { return now }})
	res, _ := footprint.Execute(context.Background(), plan, footprint.ModeReap, d, localLease(t))
	if got := outcome(t, res, TypeQueue, idle).Outcome; got != footprint.OutcomeGone {
		t.Errorf("a queue gone before the teardown: %s, want gone", got)
	}
}

// A grant whose queue SQS says does not exist, while ListQueues still lists
// it, fails its re-check: the queue may still be in use (calque#281).
func TestGrantOfUnreachableQueueFails(t *testing.T) {
	a := seed()
	busy := PoolQueueName("org/busy")
	on := unreachable(a, busy, "GetQueueUrl")
	_, c := inventory(t, a)
	on.Store(true)
	d := newDeleter(c, DeleterOptions{Regions: []string{"us-east-1", "us-west-2"}, Now: func() time.Time { return now }})
	why, err := d.queueActivity(context.Background(), a.QueueARN("us-east-1", busy))
	if why != "" || !errors.Is(err, ErrQueueUnreachable) {
		t.Errorf("queueActivity of an unreachable queue: %q, %v; want ErrQueueUnreachable", why, err)
	}
	gone := a.QueueARN("us-east-1", PoolQueueName("org/gone"))
	if why, err := d.queueActivity(context.Background(), gone); why != "" || err != nil {
		t.Errorf("queueActivity of a gone queue: %q, %v; want not active, no error", why, err)
	}
}

type listing struct {
	pages [][]string
	err   error
	calls int
}

func (l *listing) ListQueues(_ context.Context, in *sqs.ListQueuesInput, _ ...func(*sqs.Options)) (*sqs.ListQueuesOutput, error) {
	if l.err != nil {
		return nil, l.err
	}
	i := l.calls
	l.calls++
	out := &sqs.ListQueuesOutput{QueueUrls: l.pages[i]}
	if i+1 < len(l.pages) {
		out.NextToken = aws.String("next")
	}
	return out, nil
}

func TestConfirmQueueGone(t *testing.T) {
	const u = "https://sqs.us-east-1.amazonaws.com/" + acct + "/"
	denied := errors.New("AccessDenied")
	for _, tc := range []struct {
		name  string
		l     *listing
		want  error
		calls int
	}{
		{"not listed", &listing{pages: [][]string{{}}}, nil, 1},
		{"only a longer name listed", &listing{pages: [][]string{{u + "q-2", u + "q-dlq"}}}, nil, 1},
		{"listed", &listing{pages: [][]string{{u + "q"}}}, ErrQueueUnreachable, 1},
		{"listed on the second page", &listing{pages: [][]string{{u + "q-2"}, {u + "q"}}}, ErrQueueUnreachable, 2},
		{"the listing fails", &listing{err: denied}, denied, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ConfirmQueueGone(context.Background(), tc.l, "q")
			if (tc.want == nil) != (err == nil) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Errorf("ConfirmQueueGone: %v; want %v", err, tc.want)
			}
			if tc.calls > 0 && tc.l.calls != tc.calls {
				t.Errorf("ListQueues called %d times, want %d", tc.l.calls, tc.calls)
			}
		})
	}
}

// queueAPI is a QueueDeleter whose GetQueueUrl or DeleteQueue says the queue
// does not exist; with a listing it is a QueueLister too.
type queueAPI struct {
	urlGone, deleteGone bool
}

func (q queueAPI) GetQueueUrl(context.Context, *sqs.GetQueueUrlInput, ...func(*sqs.Options)) (*sqs.GetQueueUrlOutput, error) {
	if q.urlGone {
		return nil, &sqstypes.QueueDoesNotExist{}
	}
	return &sqs.GetQueueUrlOutput{QueueUrl: aws.String("https://sqs/" + acct + "/q")}, nil
}

func (q queueAPI) DeleteQueue(context.Context, *sqs.DeleteQueueInput, ...func(*sqs.Options)) (*sqs.DeleteQueueOutput, error) {
	if q.deleteGone {
		return nil, &sqstypes.QueueDoesNotExist{}
	}
	return &sqs.DeleteQueueOutput{}, nil
}

type listingQueueAPI struct {
	queueAPI
	*listing
}

func TestDeleteQueueIfExistsConfirmsNotFound(t *testing.T) {
	listed := func() *listing { return &listing{pages: [][]string{{"https://sqs/" + acct + "/q"}}} }
	unlisted := func() *listing { return &listing{pages: [][]string{{}}} }
	for _, tc := range []struct {
		name string
		api  QueueDeleter
		want error
	}{
		{"deleted", queueAPI{}, nil},
		{"no url, no listing to confirm with", queueAPI{urlGone: true}, nil},
		{"no url, not listed", listingQueueAPI{queueAPI{urlGone: true}, unlisted()}, nil},
		{"no url, still listed", listingQueueAPI{queueAPI{urlGone: true}, listed()}, ErrQueueUnreachable},
		{"delete says gone, not listed", listingQueueAPI{queueAPI{deleteGone: true}, unlisted()}, nil},
		{"delete says gone, still listed", listingQueueAPI{queueAPI{deleteGone: true}, listed()}, ErrQueueUnreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := DeleteQueueIfExists(context.Background(), tc.api, "q")
			if (tc.want == nil) != (err == nil) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Errorf("DeleteQueueIfExists: %v; want %v", err, tc.want)
			}
		})
	}
}
