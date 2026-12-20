// Package markcoverage holds calque's creators to the lifecycle lease
// (calque#252): its tests fail when a path from one of calque's commands
// reaches an AWS call that creates something calque's teardown may delete, or
// hands one work, without calling
// internal/lifecyclemark.Mark first.
//
// It is spawn's internal/iamcoverage TestEveryCreatorMarksTheLease, cut down
// to what calque needs: the commands are type-checked from source with
// go/packages, built into SSA, and given a call graph (RTA from each main,
// refined by VTA). The functions with a static call to lifecyclemark.Mark are
// the markers. Each main's call graph is then walked, and inside a marker the
// walk stops at what a Mark call dominates: a call or create that every path
// reaches only through the mark runs after it, and one before the mark, or on
// a branch that skips it, is followed. Every creating call still reached fails
// the test with the path to it.
//
// A creating call is recognised by its AWS SDK input type, whatever the
// receiver: a call, an interface invocation or a call through a func value
// whose signature takes a *sqs.CreateQueueInput, say. So an interface fake's
// seam, a helper in spawn or lagotto and a method value are all seen. The
// SDK's own packages are not scanned.
//
// That a refused mark stops the create, and that every other failure lets it
// go on, are the creators' own tests (internal/pool, internal/plan) and
// internal/lifecyclemark's.
//
// The package has no code outside its tests.
package markcoverage
