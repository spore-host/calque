package markcoverage

import (
	"fmt"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/callgraph/rta"
	"golang.org/x/tools/go/callgraph/vta"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"

	"github.com/spore-host/calque/internal/lifecyclemark"
	fp "github.com/spore-host/calque/pkg/calquefootprint"
)

// markFunc is the lease mark every creating path must pass through first.
const markFunc = "github.com/spore-host/calque/internal/lifecyclemark.Mark"

// createOps are, for each resource type calque's footprint names
// (calquefootprint.Patterns), the SDK operations that create one, as
// <service package>.<operation>. Whatever a teardown may delete must be marked
// active before it is made, or a teardown racing the create could delete it
// while it is being set up. TestEveryCreatorMarksTheLease fails on a type with
// no entry here or in notCreated, so the set follows the footprint rather than
// a list of today's call sites.
var createOps = map[string][]string{
	fp.TypeRole:            {"iam.CreateRole"},
	fp.TypeInstanceProfile: {"iam.CreateInstanceProfile", "iam.AddRoleToInstanceProfile"},
	fp.TypeRolePolicy:      {"iam.PutRolePolicy"},
	fp.TypeQueue:           {"sqs.CreateQueue"},
	fp.TypeSecurityGroup:   {"ec2.CreateSecurityGroup"},
	// A teardown never terminates an instance, but a running one is what keeps
	// its instance profile and role active: a launch into a teardown that has
	// already judged the profile idle loses the profile under the instance.
	fp.TypeInstance: {"ec2.RunInstances"},
	// Run staging (manifests, artifacts, Dockerfiles) is litter once it is
	// older than the grace; a write is what makes it young.
	fp.TypeObject: {"s3.PutObject"},
}

// handoffOps hand work to something a teardown may delete: a claim sent to a
// pool or run queue. A queue with no work in it may be judged idle, so the
// submit marks first like a create.
var handoffOps = []string{"sqs.SendMessage", "sqs.SendMessageBatch"}

// notCreated are footprint types calque's teardown never deletes, so their
// creates need no mark. Each needs a reason.
var notCreated = map[string]string{
	fp.TypeImage:    "a baked AMI is user data (ClassUserData): teardown lists it and leaves it to `calque ami delete`",
	fp.TypeSnapshot: "a baked AMI's snapshot is user data (ClassUserData), like its AMI",
}

// creatingExempt are functions that make a creating call that the teardown
// cannot race. Each is cut from the walk whole, and needs a reason.
var creatingExempt = map[string]string{
	"(*github.com/spore-host/calque/internal/exec.S3Sink).Put":             "writes a result under runs/<id>/results/: user data (isResultKey), which no teardown deletes",
	"(*github.com/spore-host/calque/internal/pool.S3Results).WriteSummary": "writes a run's summary.json: user data (isResultKey), which no teardown deletes",
	"github.com/spore-host/calque/cmd/warmd.putJSON":                       "warmd's only use writes the run's summary.json (man.SummaryKey): user data, which no teardown deletes",
}

// mains are the commands the gate walks: every binary calque builds.
var mains = []string{"./cmd/calque", "./cmd/warmd", "./cmd/gpuprobe"}

// TestEveryCreatorMarksTheLease: every path from one of calque's commands to
// a call that creates something calque's teardown could delete, or submits
// work to one, passes first through a function that calls lifecyclemark.Mark
// (calque#252).
//
// The markers are discovered, not listed: every reachable function with a
// static call to Mark. Each main's call graph is walked from main, and inside
// a marker the walk stops at what runs after the mark: a call, or a create,
// that a Mark call dominates (every path to it passes through the mark) is
// cut; one the mark does not dominate (made before it, or on a branch that
// skips it) is followed. creatingExempt functions are cut whole. Any creating
// call still reached is a path that creates without marking first. That a
// refused mark stops the create, and that every other failure lets it go on,
// are the creators' own tests and internal/lifecyclemark's.
func TestEveryCreatorMarksTheLease(t *testing.T) {
	prog := load(t)

	creating := map[string]bool{}
	for _, op := range handoffOps {
		creating[op] = true
	}
	for _, p := range fp.Patterns() {
		typ := p.Type
		ops, ok := createOps[typ]
		if _, exempt := notCreated[typ]; !exempt && (!ok || len(ops) == 0) {
			t.Errorf("footprint type %s has no create operations in createOps and no reason in notCreated: add one, or this gate cannot see its creates", typ)
		}
	}
	for _, ops := range createOps {
		for _, op := range ops {
			creating[op] = true
		}
	}

	markers := prog.markers()
	if len(markers) == 0 {
		t.Fatalf("found no function calling %s: the discovery has broken, or nothing marks", markFunc)
	}
	cuts := map[*ssa.Function]bool{}
	for name, why := range creatingExempt {
		f, ok := prog.byStr[name]
		if !ok {
			t.Errorf("creatingExempt names %s (%s), which is not reachable: renamed or removed?", name, why)
			continue
		}
		cuts[f] = true
	}

	// The recognition must see every listed operation somewhere, unmarked, or
	// a listed operation the code never makes (or a broken match) would pass
	// for covered.
	all := prog.calls(prog.mains, nil, nil)
	var unseen []string
	for op := range creating {
		if len(all.sites[op]) == 0 && op != "sqs.SendMessageBatch" {
			unseen = append(unseen, op)
		}
	}
	sort.Strings(unseen)
	for _, op := range unseen {
		t.Errorf("no command reaches %s even without the marks: drop it from the lists, or the recognition has broken", op)
	}

	for _, m := range prog.mains {
		checkMarked(t, prog, m.Pkg.Pkg.Path(), prog.calls([]*ssa.Function{m}, cuts, markers), creating)
	}
	checkFailIsSilent(t, prog)
	t.Logf("%d marker functions over %d reachable functions", len(markers), len(prog.byStr))
}

// TestEveryMarkFailsItsCreate: every call of lifecyclemark.Mark uses the error
// it returns. Mark fails only while a teardown runs, and the caller must then
// not create: a call that drops the error (a bare call, `_ =`, a go or defer)
// creates into a teardown that may delete what it makes.
func TestEveryMarkFailsItsCreate(t *testing.T) {
	prog := load(t)
	calls := 0
	var bad []string
	for _, f := range prog.byStr {
		for _, b := range f.Blocks {
			for _, ins := range b.Instrs {
				c, ok := ins.(ssa.CallInstruction)
				if !ok {
					continue
				}
				if callee := c.Common().StaticCallee(); callee == nil || callee.String() != markFunc {
					continue
				}
				calls++
				if call, ok := c.(*ssa.Call); ok && resultUsed(call) {
					continue
				}
				bad = append(bad, f.String()+" at "+prog.pos(c.Pos(), f))
			}
		}
	}
	if calls == 0 {
		t.Fatalf("found no call of %s: the discovery has broken, or nothing marks", markFunc)
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("%s drops the error lifecyclemark.Mark returns: a teardown is running when it fails, and the create must not go on (return the error before creating)", b)
	}
	t.Logf("%d calls of %s, each using its error", calls, markFunc)
}

// TestMarkCallsOnlyWhatRequiredActionsGrants: every DynamoDB operation Mark
// can reach is one lifecyclemark.RequiredActions names (TransactWriteItems is
// authorized per item, as a ConditionCheckItem and an UpdateItem). An action
// Mark gained in libs that the list missed would send a user to grant
// something that still fails. internal/lifecyclemark's
// TestRequiredActionsAreWhatMarkCalls checks the other half, by running Mark.
func TestMarkCallsOnlyWhatRequiredActionsGrants(t *testing.T) {
	prog := load(t)
	mark, ok := prog.byStr[markFunc]
	if !ok {
		t.Fatalf("%s is not reachable from calque's commands", markFunc)
	}
	granted := map[string]bool{}
	for _, a := range lifecyclemark.RequiredActions {
		granted[a] = true
	}
	inv := prog.calls([]*ssa.Function{mark}, nil, nil)
	var reached []string
	for op := range inv.sites {
		name, ok := strings.CutPrefix(op, "dynamodb.")
		if !ok {
			continue
		}
		reached = append(reached, name)
		need := []string{"dynamodb:" + name}
		if name == "TransactWriteItems" {
			need = []string{"dynamodb:ConditionCheckItem", "dynamodb:UpdateItem"}
		}
		for _, a := range need {
			if !granted[a] {
				t.Errorf("Mark can call dynamodb %s (at %s), which needs %s: add it to lifecyclemark.RequiredActions and the docs", name, inv.sites[op][0].pos, a)
			}
		}
	}
	if len(reached) == 0 {
		t.Fatal("Mark reaches no DynamoDB operation: the walk has broken")
	}
	sort.Strings(reached)
	t.Logf("Mark reaches dynamodb %s", strings.Join(reached, ", "))
}

// markFail is where every failed mark goes.
const markFail = "(*github.com/spore-host/calque/internal/lifecyclemark.marker).fail"

// checkFailIsSilent: a failed mark prints nothing the user sees. Most users'
// IAM lacks the lease actions, and each invocation is a new process, so a
// print here, even once per process, is a line on every run. (A teardown that
// made the mark give up is the error fail returns: the caller refuses its
// create with it, and that is what the user sees.) fail may only log, through
// the marker's diagnostic logger (a call through a func value, which writes
// under CALQUE_DEBUG); it must make no fmt or log call of its own and must not
// name os.Stdout or os.Stderr.
func checkFailIsSilent(t *testing.T, prog *program) {
	t.Helper()
	f, ok := prog.byStr[markFail]
	if !ok {
		t.Fatalf("%s is not reachable (the failure path moved; point this check at it)", markFail)
	}
	logs := 0
	for _, b := range f.Blocks {
		for _, ins := range b.Instrs {
			for _, op := range ins.Operands(nil) {
				if g, ok := (*op).(*ssa.Global); ok && (g.String() == "os.Stdout" || g.String() == "os.Stderr") {
					t.Errorf("%s names %s: a failed mark must not print to the user", markFail, g.String())
				}
			}
			c, ok := ins.(ssa.CallInstruction)
			if !ok {
				continue
			}
			if callee := c.Common().StaticCallee(); callee != nil {
				if pkg := callee.Package(); pkg != nil && (pkg.Pkg.Path() == "fmt" && (strings.HasPrefix(callee.Name(), "Fprint") ||
					strings.HasPrefix(callee.Name(), "Print")) || pkg.Pkg.Path() == "log") {
					t.Errorf("%s calls %s: a failed mark may only use the marker's diagnostic logger", markFail, callee)
				}
				continue
			}
			if !c.Common().IsInvoke() {
				logs++ // a call through a func value: the marker's debugf
			}
		}
	}
	if logs == 0 {
		t.Errorf("%s makes no diagnostic log call: a failed mark must leave a line under CALQUE_DEBUG", markFail)
	}
}

// checkMarked fails on every creating operation inv still reaches.
//
// A site in a closure counts only when the closure's body can run unmarked
// (inventory.unmarked). The call graph cannot tell apart the closures handed to
// a shared helper (a retry wrapper takes many), so a helper reached from an
// unmarked path appears to call every closure any caller ever passed it. A
// closure is only made when its enclosing function runs, so it is covered
// exactly when that function is, at the point it makes the closure.
func checkMarked(t *testing.T, prog *program, what string, inv inventory, creating map[string]bool) {
	t.Helper()
	var bad []string
	for op, sites := range inv.sites {
		if !creating[op] {
			continue
		}
		for _, s := range sites {
			if !inv.unmarked(prog, s.fn) {
				continue
			}
			bad = append(bad, op+" at "+s.pos+" via "+strings.Join(inv.pathTo(s.fn), " -> "))
			break
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("%s creates without marking the lifecycle lease first (call lifecyclemark.Mark before the create, and return its error): %s", what, b)
	}
}

// resultUsed reports whether call's value is used by an instruction (a
// DebugRef is not a use).
func resultUsed(call *ssa.Call) bool {
	refs := call.Referrers()
	if refs == nil {
		return false
	}
	for _, r := range *refs {
		if _, debug := r.(*ssa.DebugRef); !debug {
			return true
		}
	}
	return false
}

// The loader and walk, after spawn's internal/iamcoverage.

// sdkRoot is the AWS SDK for Go v2 module family: loaded for its types, never
// scanned for calls.
const sdkRoot = "github.com/aws/aws-sdk-go-v2/"

// sdkServicePrefix is where every generated service client lives.
const sdkServicePrefix = sdkRoot + "service/"

// boundaryOps are SDK library calls, outside the service clients, that make
// an operation on the caller's behalf. The SDK is not scanned, so they are
// mapped at their API.
var boundaryOps = map[string]string{
	"(*github.com/aws/aws-sdk-go-v2/feature/s3/manager.Uploader).Upload": "s3.PutObject",
}

type program struct {
	root  string
	fset  *token.FileSet
	cg    *callgraph.Graph
	byStr map[string]*ssa.Function
	mains []*ssa.Function
	ops   map[*ssa.Function][]site
	mu    sync.Mutex
}

type site struct {
	fn  *ssa.Function
	ins ssa.Instruction
	pos string
	op  string
}

// markers maps every reachable function with a static call to Mark to those
// calls.
func (p *program) markers() map[*ssa.Function][]ssa.Instruction {
	out := map[*ssa.Function][]ssa.Instruction{}
	for _, f := range p.byStr {
		for _, b := range f.Blocks {
			for _, ins := range b.Instrs {
				c, ok := ins.(ssa.CallInstruction)
				if !ok {
					continue
				}
				if callee := c.Common().StaticCallee(); callee != nil && callee.String() == markFunc {
					out[f] = append(out[f], ins)
				}
			}
		}
	}
	return out
}

// afterMark reports whether every path to ins passes through one of marks
// first: a mark in an earlier instruction of ins's block, or in a block that
// dominates it.
func afterMark(marks []ssa.Instruction, ins ssa.Instruction) bool {
	if ins == nil || ins.Block() == nil {
		return false
	}
	for _, m := range marks {
		mb, ib := m.Block(), ins.Block()
		if mb != ib {
			if mb.Dominates(ib) {
				return true
			}
			continue
		}
		for _, x := range ib.Instrs {
			if x == m {
				return true // m comes first
			}
			if x == ins {
				break
			}
		}
	}
	return false
}

var (
	loadOnce sync.Once
	loaded   *program
	loadErr  error
)

// load type-checks calque's commands and their dependencies from source, once
// per test binary, and builds the call graph. Module downloads are disabled:
// a module missing from the cache is an error naming it, not a fetch.
func load(t *testing.T) *program {
	t.Helper()
	if testing.Short() {
		t.Skip("loads and analyses every calque command from source")
	}
	loadOnce.Do(func() { loaded, loadErr = loadProgram("../..", mains) })
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	return loaded
}

func loadProgram(dir string, patterns []string) (*program, error) {
	env := append(os.Environ(),
		"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0",
		"GOFLAGS=-mod=readonly", "GOPROXY=off", "GOWORK=off")
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadAllSyntax, Dir: dir, Env: env}, patterns...)
	if err != nil {
		return nil, fmt.Errorf("load %v: %w", patterns, err)
	}
	var errs []string
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		for _, e := range p.Errors {
			errs = append(errs, e.Error())
		}
	})
	if len(errs) > 0 {
		if len(errs) > 10 {
			errs = append(errs[:10], fmt.Sprintf("... and %d more", len(errs)-10))
		}
		return nil, fmt.Errorf("load %v: %s\n(a module missing from the cache needs `go mod download`; this loader never fetches)",
			patterns, strings.Join(errs, "\n"))
	}

	sp := ssa.NewProgram(pkgs[0].Fset, ssa.InstantiateGenerics)
	var mainPkgs []*ssa.Package
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		// Service packages are huge and only their signatures matter.
		if strings.HasPrefix(p.PkgPath, sdkServicePrefix) {
			sp.CreatePackage(p.Types, nil, nil, true)
			return
		}
		pkg := sp.CreatePackage(p.Types, p.Syntax, p.TypesInfo, true)
		if p.Name == "main" {
			mainPkgs = append(mainPkgs, pkg)
		}
	})
	sp.Build()
	if len(mainPkgs) != len(patterns) {
		return nil, fmt.Errorf("load %v: found %d main packages", patterns, len(mainPkgs))
	}
	sort.Slice(mainPkgs, func(i, j int) bool { return mainPkgs[i].Pkg.Path() < mainPkgs[j].Pkg.Path() })

	var roots, mainFns []*ssa.Function
	for _, m := range mainPkgs {
		mf := m.Func("main")
		if mf == nil {
			return nil, fmt.Errorf("%s has no func main", m.Pkg.Path())
		}
		mainFns = append(mainFns, mf)
		roots = append(roots, mf, m.Func("init"))
	}
	res := rta.Analyze(roots, true)
	funcs := make(map[*ssa.Function]bool, len(res.Reachable))
	for f := range res.Reachable {
		funcs[f] = true
	}
	cg := vta.CallGraph(funcs, res.CallGraph)
	byStr := make(map[string]*ssa.Function, len(funcs))
	for f := range funcs {
		byStr[f.String()] = f
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	return &program{root: root + string(filepath.Separator), fset: sp.Fset, cg: cg, byStr: byStr, mains: mainFns,
		ops: map[*ssa.Function][]site{}}, nil
}

// inventory is where each operation is reached from a set of roots.
type inventory struct {
	sites   map[string][]site
	parent  map[*ssa.Function]*ssa.Function
	markers map[*ssa.Function][]ssa.Instruction
}

// pathTo is the call chain from a root to f, outermost first, or nil if f was
// not reached.
func (inv inventory) pathTo(f *ssa.Function) []string {
	if _, ok := inv.parent[f]; !ok {
		return nil
	}
	var chain []string
	for i := 0; i < 64 && f != nil; i++ {
		chain = append(chain, f.String())
		p := inv.parent[f]
		if p == f {
			break
		}
		f = p
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
}

// unmarked reports whether f's body can run without a mark first: f was
// reached, and, for a closure, its enclosing function's body can run unmarked
// and makes the closure somewhere its marks do not dominate.
func (inv inventory) unmarked(p *program, f *ssa.Function) bool {
	if _, ok := inv.parent[f]; !ok {
		return false
	}
	for f.Parent() != nil {
		enc := f.Parent()
		if _, ok := inv.parent[enc]; !ok {
			return false
		}
		if marks := inv.markers[enc]; len(marks) > 0 && !p.madeBeforeMark(enc, f, marks) {
			return false
		}
		f = enc
	}
	return true
}

// madeBeforeMark reports whether enc refers to its closure fn (makes it, or
// names it) anywhere its marks do not dominate.
func (p *program) madeBeforeMark(enc, fn *ssa.Function, marks []ssa.Instruction) bool {
	for _, b := range enc.Blocks {
		for _, ins := range b.Instrs {
			for _, v := range ins.Operands(nil) {
				if v != nil && *v == fn && !afterMark(marks, ins) {
					return true
				}
			}
		}
	}
	return false
}

// calls walks everything reachable from roots and collects the operations it
// makes. A cut is neither walked nor scanned. In a marker, a call or an
// operation its marks dominate is skipped: it runs only after a mark.
func (p *program) calls(roots []*ssa.Function, cuts map[*ssa.Function]bool, markers map[*ssa.Function][]ssa.Instruction) inventory {
	parent := map[*ssa.Function]*ssa.Function{}
	var queue []*ssa.Function
	for _, r := range roots {
		if _, seen := parent[r]; !seen && !cuts[r] {
			parent[r] = r
			queue = append(queue, r)
		}
	}
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		n := p.cg.Nodes[f]
		if n == nil {
			continue
		}
		marks := markers[f]
		for _, e := range n.Out {
			g := e.Callee.Func
			if _, seen := parent[g]; seen || cuts[g] {
				continue
			}
			if len(marks) > 0 && e.Site != nil && afterMark(marks, e.Site) {
				continue
			}
			parent[g] = f
			queue = append(queue, g)
		}
	}
	inv := inventory{sites: map[string][]site{}, parent: parent, markers: markers}
	for f := range parent {
		marks := markers[f]
		for _, s := range p.opsIn(f) {
			if len(marks) > 0 && afterMark(marks, s.ins) {
				continue
			}
			inv.sites[s.op] = append(inv.sites[s.op], s)
		}
	}
	for op := range inv.sites {
		s := inv.sites[op]
		sort.Slice(s, func(i, j int) bool { return s[i].pos < s[j].pos })
	}
	return inv
}

// opsIn scans one function for operations, once.
func (p *program) opsIn(f *ssa.Function) []site {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.ops[f]; ok {
		return s
	}
	var out []site
	if pkg := funcPkgPath(f); !strings.HasPrefix(pkg, sdkRoot) {
		for _, b := range f.Blocks {
			for _, ins := range b.Instrs {
				for _, op := range operationsAt(ins) {
					out = append(out, site{fn: f, ins: ins, pos: p.pos(ins.Pos(), f), op: op})
				}
			}
		}
	}
	p.ops[f] = out
	return out
}

// operationsAt recognises the SDK operations an instruction makes or refers
// to: an interface invocation, a static call, or a method value, whose
// signature takes a *<Op>Input from an SDK service package.
func operationsAt(ins ssa.Instruction) []string {
	var out []string
	if call, ok := ins.(ssa.CallInstruction); ok {
		com := call.Common()
		if com.IsInvoke() {
			sig, _ := com.Method.Type().(*types.Signature)
			if op, ok := opFromMethod(com.Method.Name(), sig); ok {
				out = append(out, op)
			}
		} else if f := com.StaticCallee(); f != nil {
			if op, ok := boundaryOps[f.String()]; ok {
				out = append(out, op)
			}
		}
	}
	for _, v := range ins.Operands(nil) {
		if v == nil || *v == nil {
			continue
		}
		fn, ok := (*v).(*ssa.Function)
		if !ok {
			continue
		}
		name := strings.TrimSuffix(strings.TrimSuffix(fn.Name(), "$bound"), "$thunk")
		if op, ok := opFromMethod(name, fn.Signature); ok {
			out = append(out, op)
		}
	}
	return out
}

// opFromMethod recognises the operation shape: a method or function named Op
// taking a *<Op>Input from an SDK service package. It returns
// "<service>.<Op>", e.g. "sqs.CreateQueue".
func opFromMethod(name string, sig *types.Signature) (string, bool) {
	if sig == nil {
		return "", false
	}
	params := sig.Params()
	for i := 0; i < params.Len(); i++ {
		ptr, ok := params.At(i).Type().(*types.Pointer)
		if !ok {
			continue
		}
		n, ok := ptr.Elem().(*types.Named)
		if !ok || n.Obj().Pkg() == nil {
			continue
		}
		pkg := n.Obj().Pkg().Path()
		opName, ok := strings.CutSuffix(n.Obj().Name(), "Input")
		if !ok || opName == "" || name != opName || !strings.HasPrefix(pkg, sdkServicePrefix) {
			continue
		}
		return pkg[strings.LastIndex(pkg, "/")+1:] + "." + opName, true
	}
	return "", false
}

func (p *program) pos(pos token.Pos, f *ssa.Function) string {
	if !pos.IsValid() {
		pos = f.Pos()
	}
	if !pos.IsValid() {
		return f.String()
	}
	pp := p.fset.Position(pos)
	file := pp.Filename
	if real, err := filepath.EvalSymlinks(file); err == nil {
		file = real
	}
	file = strings.TrimPrefix(file, p.root)
	if i := strings.Index(file, "/pkg/mod/"); i >= 0 {
		file = file[i+len("/pkg/mod/"):] // module cache: module@version/path
	}
	return fmt.Sprintf("%s:%d", filepath.ToSlash(file), pp.Line)
}

func funcPkgPath(fn *ssa.Function) string {
	if fn.Pkg != nil {
		return fn.Pkg.Pkg.Path()
	}
	if obj := fn.Object(); obj != nil && obj.Pkg() != nil {
		return obj.Pkg().Path()
	}
	return ""
}
