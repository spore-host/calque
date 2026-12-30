package mps

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/spore-host/calque/internal/shq/shqtest"
)

// TestRequireOptInRefusesByDefault proves the opt-in gate blocks any
// MPS-enabling call site that hasn't explicitly set it — mirrors
// cmd/calque/main.go's --i-understand-this-spends-money discipline for a
// DIFFERENT risk category (availability/blast-radius, not billing).
func TestRequireOptInRefusesByDefault(t *testing.T) {
	if err := RequireOptIn(false); !errors.Is(err, ErrOptInRequired) {
		t.Errorf("RequireOptIn(false) = %v, want ErrOptInRequired", err)
	}
	if err := RequireOptIn(true); err != nil {
		t.Errorf("RequireOptIn(true) = %v, want nil", err)
	}
}

// TestConservativeCoordinatorRestartsEveryClientOnAnyCrash is the core
// blast-radius proof (calque#108): MPS gives no per-client isolation, so
// under the Conservative policy, ONE client crashing must restart EVERY
// registered client sharing that MPS context — including itself and every
// sibling, not just the one that actually crashed.
func TestConservativeCoordinatorRestartsEveryClientOnAnyCrash(t *testing.T) {
	c, err := NewCoordinator(Conservative)
	if err != nil {
		t.Fatalf("NewCoordinator(Conservative) = %v, want nil error", err)
	}

	var mu sync.Mutex
	restarted := map[ClientID]int{}
	record := func(id ClientID) func(ClientID) {
		return func(_ ClientID) {
			mu.Lock()
			defer mu.Unlock()
			restarted[id]++
		}
	}

	c.Register("client-0", record("client-0"))
	c.Register("client-1", record("client-1"))
	c.Register("client-2", record("client-2"))

	c.NotifyCrash("client-1") // only client-1 actually crashed

	mu.Lock()
	defer mu.Unlock()
	for _, id := range []ClientID{"client-0", "client-1", "client-2"} {
		if restarted[id] != 1 {
			t.Errorf("client %q restarted %d times, want exactly 1 (conservative fanout must restart every sibling, not just the crashed one)", id, restarted[id])
		}
	}
}

// TestUnregisterExcludesClientFromFutureFanout proves a cleanly-shut-down
// client (e.g. it finished its work and checked in via tenancy.CheckIn) is
// not spuriously "restarted" after it's gone.
func TestUnregisterExcludesClientFromFutureFanout(t *testing.T) {
	c, err := NewCoordinator(Conservative)
	if err != nil {
		t.Fatalf("NewCoordinator(Conservative) = %v, want nil error", err)
	}
	calls := 0
	c.Register("client-0", func(ClientID) { calls++ })
	c.Register("client-1", func(ClientID) { calls++ })

	c.Unregister("client-0")
	c.NotifyCrash("client-1")

	if calls != 1 {
		t.Errorf("calls = %d, want 1 (client-0 was unregistered and must not be restarted)", calls)
	}
}

// TestOptimisticPolicyErrorsAtConstruction proves selecting the unimplemented
// Optimistic policy fails LOUDLY at NewCoordinator construction time (an
// error a caller must handle immediately) rather than succeeding silently
// and only failing later, deep inside NotifyCrash, when a crash actually
// happens in production — which would look like a working isolation
// guarantee MPS does not actually provide until it was too late to matter.
func TestOptimisticPolicyErrorsAtConstruction(t *testing.T) {
	c, err := NewCoordinator(Optimistic)
	if err == nil {
		t.Fatal("NewCoordinator(Optimistic) = nil error, want an error (Optimistic is not implemented)")
	}
	if c != nil {
		t.Errorf("NewCoordinator(Optimistic) = %v, want nil Coordinator alongside the error", c)
	}
	if !strings.Contains(err.Error(), "Optimistic") {
		t.Errorf("NewCoordinator(Optimistic) error = %q, want it to mention the Optimistic policy by name", err.Error())
	}
}

// TestUnknownPolicyErrorsAtConstruction proves any BlastRadiusPolicy value
// other than Conservative or Optimistic (e.g. an unrecognized string) is
// also rejected at construction, not just the documented Optimistic case.
func TestUnknownPolicyErrorsAtConstruction(t *testing.T) {
	c, err := NewCoordinator(BlastRadiusPolicy("bogus"))
	if err == nil {
		t.Fatal("NewCoordinator(\"bogus\") = nil error, want an error (unknown policy)")
	}
	if c != nil {
		t.Errorf("NewCoordinator(\"bogus\") = %v, want nil Coordinator alongside the error", c)
	}
}

// TestStartDaemonScriptPinsPipeAndLogDirs proves the emitted script scopes
// the MPS daemon to explicit, GPU-specific directories rather than relying
// on ambient defaults that would collide across multiple GPUs on one
// instance.
func TestStartDaemonScriptPinsPipeAndLogDirs(t *testing.T) {
	script := StartDaemonScript(0, "/tmp/mps-0/pipe", "/tmp/mps-0/log")
	if !strings.Contains(script, "CUDA_VISIBLE_DEVICES=0") {
		t.Errorf("script does not pin the GPU index:\n%s", script)
	}
	if !strings.Contains(script, "CUDA_MPS_PIPE_DIRECTORY=/tmp/mps-0/pipe") {
		t.Errorf("script does not pin the pipe directory:\n%s", script)
	}
	if !strings.Contains(script, "CUDA_MPS_LOG_DIRECTORY=/tmp/mps-0/log") {
		t.Errorf("script does not pin the log directory:\n%s", script)
	}
	if !strings.Contains(script, "mkdir -p /tmp/mps-0/pipe /tmp/mps-0/log") {
		t.Errorf("script does not create the pinned directories before starting the daemon:\n%s", script)
	}
}

// TestStopDaemonScriptTargetsPipeDir proves the stop command addresses the
// SAME pipe directory a start command used, so it quits the right daemon on
// a multi-GPU instance rather than whichever one ambient env vars point at.
func TestStopDaemonScriptTargetsPipeDir(t *testing.T) {
	script := StopDaemonScript("/tmp/mps-0/pipe")
	if !strings.Contains(script, "CUDA_MPS_PIPE_DIRECTORY=/tmp/mps-0/pipe") {
		t.Errorf("stop script does not target the given pipe dir:\n%s", script)
	}
	if !strings.Contains(script, "echo quit") {
		t.Errorf("stop script does not send the quit command:\n%s", script)
	}
}

// TestClientEnvCarriesThePipeDir proves the per-client env map a
// process-launch layer would pass to warmd names the SAME pipe directory
// its daemon was started with — this is what makes several warmd processes
// actually SHARE one MPS context rather than each starting/using a private
// default.
func TestClientEnvCarriesThePipeDir(t *testing.T) {
	env := ClientEnv("/tmp/mps-0/pipe")
	if env["CUDA_MPS_PIPE_DIRECTORY"] != "/tmp/mps-0/pipe" {
		t.Errorf("ClientEnv = %v, want CUDA_MPS_PIPE_DIRECTORY=/tmp/mps-0/pipe", env)
	}
}

// TestCoordinatorConcurrentAccessDoesNotRace proves Coordinator.clients is
// now safe under concurrent Register/Unregister/NotifyCrash calls (calque#126).
// It doesn't assert on any particular restart count — with Register and
// Unregister racing against each other, which clients are present at the
// moment a given NotifyCrash fans out is inherently nondeterministic. The
// point of this test is solely to give `go test -race` unguarded concurrent
// map access to catch; run it with `go test -race ./internal/mps/...` to
// actually exercise that guarantee.
func TestCoordinatorConcurrentAccessDoesNotRace(t *testing.T) {
	c, err := NewCoordinator(Conservative)
	if err != nil {
		t.Fatalf("NewCoordinator(Conservative) = %v, want nil error", err)
	}

	const goroutines = 8
	const iterations = 50

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				id := ClientID(fmt.Sprintf("client-%d", g))
				c.Register(id, func(ClientID) {})
				c.NotifyCrash(id)
				c.Unregister(id)
			}
		}(g)
	}
	wg.Wait()
}

// TestDaemonScripts_ValuesAreOneWord (calque#279): the pipe and log
// directories are quoted twice: as words of the script, and inside the `sh
// -c` command it hands sudo. Run the script, then the command sudo got: each
// directory reaches mkdir, and the daemon's environment, exactly as it was,
// and nothing in it runs.
func TestDaemonScripts_ValuesAreOneWord(t *testing.T) {
	bash, shells := shqtest.Bash(t), shqtest.Shells(t)
	for i, v := range shqtest.Values {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			sb := shqtest.New(t, "sudo", "nohup", "nvidia-cuda-mps-control")
			sb.Env = []string{"CUDA_VISIBLE_DEVICES", "CUDA_MPS_PIPE_DIRECTORY", "CUDA_MPS_LOG_DIRECTORY"}
			pipe, log := "/tmp/mps/"+v+"/pipe", "/tmp/mps/"+v+"/log"
			script := StartDaemonScript(1, pipe, log)
			for _, sh := range shells {
				shqtest.Syntax(t, sh, script)
			}
			r := sb.Run(bash, script)
			what := fmt.Sprintf("start %q", v)
			inner := sudoCommand(r)
			shqtest.Expect(t, what, r, script,
				[]string{"sudo", "mkdir", "-p", pipe, log},
				append([]string{"sudo", "sh", "-c"}, inner...))
			if len(inner) != 1 {
				t.Fatalf("%s: sudo sh -c got %q, want one command", what, inner)
			}
			for _, sh := range shells {
				ir := sb.Run(sh, inner[0])
				shqtest.Expect(t, sh+" "+what+" (sh -c)", ir, inner[0], []string{"nohup", "nvidia-cuda-mps-control", "-d"})
				for _, c := range ir.Calls {
					if c.Env["CUDA_VISIBLE_DEVICES"] != "1" || c.Env["CUDA_MPS_PIPE_DIRECTORY"] != pipe || c.Env["CUDA_MPS_LOG_DIRECTORY"] != log {
						t.Errorf("%s %s: the daemon's environment is %q", sh, what, c.Env)
					}
				}
			}

			script = StopDaemonScript(pipe)
			for _, sh := range shells {
				shqtest.Syntax(t, sh, script)
				r := sb.Run(sh, script)
				inner := sudoCommand(r)
				if len(r.Calls) != 1 || len(inner) != 1 || len(r.Pwned) > 0 {
					t.Fatalf("%s stop %q: calls %v (ran a command from a value: %q), want one sudo sh -c", sh, v, r.Calls, r.Pwned)
				}
				ir := sb.Run(sh, inner[0])
				shqtest.Expect(t, fmt.Sprintf("%s stop %q (sh -c)", sh, v), ir, inner[0], []string{"nvidia-cuda-mps-control"})
				for _, c := range ir.Calls {
					if c.Env["CUDA_MPS_PIPE_DIRECTORY"] != pipe {
						t.Errorf("%s stop %q: the daemon's environment is %q", sh, v, c.Env)
					}
				}
			}
		})
	}
}

// sudoCommand is the command a `sudo sh -c CMD` call in r got.
func sudoCommand(r shqtest.Result) []string {
	for _, c := range r.Find("sudo", "sh", "-c") {
		return c.Args[2:]
	}
	return nil
}
